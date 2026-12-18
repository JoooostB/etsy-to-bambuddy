package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Bridge turns Etsy order lines into Bambuddy batches. Each line becomes one
// batch with external_ref "<receipt>:<transaction>", which Bambuddy keeps unique;
// that makes every step safe to repeat after a crash.
type Bridge struct {
	cfg      Config
	etsy     *Etsy
	bambuddy *Bambuddy
	notify   *Notifier

	done     map[int64]bool // receipts with nothing left to do
	failures int
	lastTick atomic.Int64
}

func newBridge(c Config, e *Etsy, b *Bambuddy, n *Notifier) *Bridge {
	br := &Bridge{cfg: c, etsy: e, bambuddy: b, notify: n, done: map[int64]bool{}}
	br.lastTick.Store(time.Now().Unix())
	return br
}

// Healthy reports whether the loop is still turning. Etsy or Bambuddy being down
// does not count: a restart would not fix that.
func (b *Bridge) Healthy() bool {
	return time.Since(time.Unix(b.lastTick.Load(), 0)) < 3*b.cfg.PollInterval
}

// Run polls until ctx ends. A value on wake triggers a poll right away.
func (b *Bridge) Run(ctx context.Context, wake <-chan struct{}) {
	t := time.NewTicker(b.cfg.PollInterval)
	defer t.Stop()
	for {
		b.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-wake:
		}
	}
}

func (b *Bridge) tick(ctx context.Context) {
	err := b.Poll(ctx)
	b.lastTick.Store(time.Now().Unix())
	switch {
	case ctx.Err() != nil:
	case errors.Is(err, errNeedsLogin):
		b.notify.Send(ctx, Event{"needs_login", "etsy-to-bambuddy-login", "Etsy login needed",
			"etsy-to-bambuddy has no valid Etsy login, so new orders are not queued. See the README for the login step."})
	case err != nil:
		b.failures++
		slog.Error("poll failed", "error", err, "in_a_row", b.failures)
		if b.failures >= 3 {
			b.notify.Send(ctx, Event{"error", "etsy-to-bambuddy-error", "etsy-to-bambuddy is failing",
				fmt.Sprintf("New orders are not queued: %v.", err)})
		}
	default:
		b.failures = 0
		b.notify.Resolve("etsy-to-bambuddy-login")
		b.notify.Resolve("etsy-to-bambuddy-error")
		b.notify.Heartbeat(ctx)
	}
}

// Poll handles all open orders once.
func (b *Bridge) Poll(ctx context.Context) error {
	receipts, err := b.etsy.OpenReceipts(ctx)
	if err != nil {
		return err
	}
	receipts = slices.DeleteFunc(receipts, func(r Receipt) bool { return b.done[r.ID] })
	if len(receipts) > 0 {
		files, err := b.bambuddy.Files(ctx)
		if err != nil {
			return err
		}
		bySKU := b.indexFiles(files)
		for _, r := range receipts {
			complete := true
			for _, t := range r.Transactions {
				ok, err := b.line(ctx, r, t, bySKU)
				if err != nil {
					return fmt.Errorf("order %d: %w", r.ID, err)
				}
				complete = complete && ok
			}
			if complete {
				b.done[r.ID] = true
			}
		}
	}
	return b.cancelled(ctx)
}

func normalSKU(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// product is what a SKU tag points at: a whole file, or one plate of it.
type product struct {
	File
	plate int // 0 is every plate
}

// A tag is "<prefix><SKU>" or "<prefix><SKU>#<plate>".
var plateSuffix = regexp.MustCompile(`^(.*\S)\s*#([1-9][0-9]{0,3})$`)

func (b *Bridge) indexFiles(files []File) map[string][]product {
	prefix := strings.ToLower(b.cfg.SKUTagPrefix)
	m := map[string][]product{}
	for _, f := range files {
		for _, tag := range f.Tags {
			sku, ok := strings.CutPrefix(normalSKU(tag.Name), prefix)
			if !ok {
				continue
			}
			p := product{File: f}
			if x := plateSuffix.FindStringSubmatch(sku); x != nil {
				sku = x[1]
				p.plate, _ = strconv.Atoi(x[2]) // at most four digits
			}
			if sku = normalSKU(sku); sku != "" {
				m[sku] = append(m[sku], p)
			}
		}
	}
	return m
}

// line queues one order line. It returns true when nothing is left to do for it,
// false when it has to be looked at again on the next poll.
func (b *Bridge) line(ctx context.Context, r Receipt, t Transaction, bySKU map[string][]product) (bool, error) {
	if t.IsDigital {
		return true, nil
	}
	ref := fmt.Sprintf("%d:%d", r.ID, t.ID)
	problem := func(kind, msg string) {
		b.notify.Send(ctx, Event{kind, "etsy-" + ref + "-" + kind, fmt.Sprintf("Etsy order %d not queued", r.ID), msg})
	}

	batch, err := b.bambuddy.FindBatch(ctx, ref)
	if err != nil {
		return false, err
	}
	if batch != nil && batch.Status != "active" {
		return true, nil // completed, or cancelled by hand: never queue it again
	}
	if t.Quantity < 1 || t.Quantity > b.cfg.MaxQuantity {
		problem("quantity", fmt.Sprintf("Quantity %d is outside 1-%d; queue it by hand.", t.Quantity, b.cfg.MaxQuantity))
		return false, nil
	}

	files := bySKU[normalSKU(t.SKU)]
	// A started batch needs its file only while plates are missing from the queue.
	if batch != nil && !slices.ContainsFunc(batch.Plates, func(p BatchPlate) bool { return p.jobs() == 0 }) {
		return true, nil
	}
	switch {
	case normalSKU(t.SKU) == "":
		problem("unknown_sku", fmt.Sprintf("Listing %d has no SKU on Etsy.", t.ListingID))
		return false, nil
	case len(files) == 0:
		problem("unknown_sku", fmt.Sprintf("No file in Bambuddy has the tag %s%s.", b.cfg.SKUTagPrefix, t.SKU))
		return false, nil
	case len(files) > 1:
		problem("ambiguous_sku", fmt.Sprintf("%d tags in Bambuddy point at %s; keep one.", len(files), t.SKU))
		return false, nil
	}
	file := files[0]

	targets, err := b.bambuddy.Targets(ctx, file.ID, t.Quantity)
	if why, refused := refusal(err); refused {
		problem("queue_failed", "Bambuddy refused the file: "+why)
		return false, nil
	} else if err != nil {
		return false, err
	}
	if file.plate > 0 {
		one := slices.DeleteFunc(slices.Clone(targets), func(x PlateTarget) bool { return x.plate() != file.plate })
		if len(one) == 0 {
			problem("unknown_sku", fmt.Sprintf("The tag for %s points at plate %d, which the file does not have.", t.SKU, file.plate))
			return false, nil
		}
		targets = one
	}
	if batch == nil {
		batch, err = b.bambuddy.CreateBatch(ctx, BatchCreate{
			Name:          fmt.Sprintf("Etsy %d %s", r.ID, strings.TrimSpace(t.SKU)),
			LibraryFileID: file.ID, Plates: targets, ExternalSource: externalSource, ExternalRef: ref,
		})
		var ae *apiError
		if errors.As(err, &ae) && ae.Status == http.StatusConflict {
			// It exists but is not listed: emptied by hand after it was queued.
			problem("queue_failed", "Bambuddy already has an empty batch for this order line; queue it by hand.")
			return true, nil
		}
		if why, refused := refusal(err); refused {
			problem("queue_failed", "Bambuddy refused the batch: "+why)
			return false, nil
		} else if err != nil {
			return false, err
		}
	} else if !samePlates(batch, file.File, targets) {
		problem("queue_failed", "The file for this SKU changed while the order was being queued; queue the rest by hand.")
		return true, nil
	}

	for _, target := range targets {
		if hasJobs(batch, target.PlateID) {
			continue
		}
		err := b.bambuddy.Enqueue(ctx, QueueItem{
			LibraryFileID: file.ID, BatchID: batch.ID, PlateID: target.PlateID, Quantity: target.Quantity,
			Label: fmt.Sprintf("Etsy %d", r.ID), ManualStart: b.cfg.ManualStart, TargetModel: file.SlicedForModel,
		})
		if why, refused := refusal(err); refused {
			problem("queue_failed", "Bambuddy refused the print: "+why)
			return false, nil
		} else if err != nil {
			return false, err
		}
	}
	slog.Info("order line queued", "receipt", r.ID, "transaction", t.ID, "sku", t.SKU, "quantity", t.Quantity, "batch", batch.ID)
	return true, nil
}

func samePlate(a, b *int) bool { return a == b || (a != nil && b != nil && *a == *b) }

func hasJobs(batch *Batch, plate *int) bool {
	return slices.ContainsFunc(batch.Plates, func(p BatchPlate) bool { return samePlate(p.PlateID, plate) && p.jobs() > 0 })
}

func samePlates(batch *Batch, file File, targets []PlateTarget) bool {
	if batch.LibraryFileID != file.ID || len(batch.Plates) != len(targets) {
		return false
	}
	for _, t := range targets {
		if !slices.ContainsFunc(batch.Plates, func(p BatchPlate) bool { return samePlate(p.PlateID, t.PlateID) }) {
			return false
		}
	}
	return true
}

// cancelled warns about prints for orders that were cancelled on Etsy. Removing
// them is left to the user, who can see whether one is already on the bed.
func (b *Bridge) cancelled(ctx context.Context) error {
	receipts, err := b.etsy.CancelledSince(ctx, time.Now().Add(-48*time.Hour))
	if err != nil || len(receipts) == 0 {
		return err
	}
	batches, err := b.bambuddy.ActiveBatches(ctx)
	if err != nil {
		return err
	}
	for _, r := range receipts {
		prefix := fmt.Sprintf("%d:", r.ID)
		if slices.ContainsFunc(batches, func(x Batch) bool {
			return strings.HasPrefix(x.ExternalRef, prefix) && x.Pending+x.Printing > 0
		}) {
			b.notify.Send(ctx, Event{"order_cancelled", fmt.Sprintf("etsy-%d-cancelled", r.ID),
				fmt.Sprintf("Etsy order %d was cancelled", r.ID), "It still has prints in the Bambuddy queue."})
		}
	}
	return nil
}
