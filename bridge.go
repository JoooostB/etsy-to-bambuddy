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

// Bridge turns Etsy order lines into Bambuddy batches. Each line becomes a batch
// with external_ref "<receipt>:<transaction>", which Bambuddy keeps unique; that
// makes every step safe to repeat after a crash. A line that the bridge slices
// onto beds with different numbers of copies has a batch for each. The others add
// ":<plate>x<copies>" to the ref and are queued before the one with the plain ref.
type Bridge struct {
	cfg      Config
	etsy     *Etsy
	bambuddy *Bambuddy
	notify   *Notifier

	done      map[int64]bool   // receipts with nothing left to do
	files     []File           // Bambuddy's library, as of this poll
	fits      map[plateKey]int // most copies on one bed, once a bed was too full
	sliceWait time.Duration
	failures  int
	lastTick  atomic.Int64
}

func newBridge(c Config, e *Etsy, b *Bambuddy, n *Notifier) *Bridge {
	br := &Bridge{cfg: c, etsy: e, bambuddy: b, notify: n, done: map[int64]bool{},
		fits: map[plateKey]int{}, sliceWait: time.Second}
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
		b.files = files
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
	plate  int // 0 is every plate
	pieces int // how many of the product one print gives
}

// A tag is "<prefix><SKU>", "<prefix><SKU>#<plate>" or "<prefix><SKU>#<plate>x<pieces>".
var plateSuffix = regexp.MustCompile(`^(.*\S)\s*#([1-9][0-9]{0,3})(?:x([1-9][0-9]{0,3}))?$`)

func (b *Bridge) indexFiles(files []File) map[string][]product {
	prefix := strings.ToLower(b.cfg.SKUTagPrefix)
	m := map[string][]product{}
	for _, f := range files {
		for _, tag := range f.Tags {
			sku, ok := strings.CutPrefix(normalSKU(tag.Name), prefix)
			if !ok {
				continue
			}
			p := product{File: f, pieces: 1}
			if x := plateSuffix.FindStringSubmatch(sku); x != nil {
				sku = x[1]
				p.plate, _ = strconv.Atoi(x[2]) // at most four digits
				if x[3] != "" {
					p.pieces, _ = strconv.Atoi(x[3])
				}
			}
			if sku = normalSKU(sku); sku != "" {
				m[sku] = append(m[sku], p)
			}
		}
	}
	return m
}

// conflicting reports whether the tags for one SKU leave a choice open. Several
// are fine only as different plates of one file, each with its own number of pieces.
func conflicting(products []product) bool {
	pieces, plates := map[int]bool{}, map[int]bool{}
	for _, p := range products {
		if len(products) > 1 && (p.plate == 0 || p.ID != products[0].ID || pieces[p.pieces] || plates[p.plate]) {
			return true
		}
		pieces[p.pieces], plates[p.plate] = true, true
	}
	return false
}

// plan picks the plates for quantity pieces, fullest plates first. all holds the
// plates the file really has. The second result says why it is not possible.
func plan(products []product, all []PlateTarget, quantity int) ([]PlateTarget, string) {
	if products[0].plate == 0 {
		return all, ""
	}
	products = slices.SortedFunc(slices.Values(products), func(a, b product) int { return b.pieces - a.pieces })
	var out []PlateTarget
	for _, p := range products {
		i := slices.IndexFunc(all, func(t PlateTarget) bool { return t.plate() == p.plate })
		if i < 0 {
			return nil, fmt.Sprintf("points at plate %d, which the file does not have", p.plate)
		}
		if runs := quantity / p.pieces; runs > 0 {
			out = append(out, PlateTarget{PlateID: all[i].PlateID, Quantity: runs})
			quantity %= p.pieces
		}
	}
	if quantity > 0 {
		return nil, fmt.Sprintf("leaves %d over: tag a plate with a single piece too", quantity)
	}
	return out, ""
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
	case conflicting(files):
		problem("ambiguous_sku", fmt.Sprintf("%d tags in Bambuddy for %s contradict each other.", len(files), t.SKU))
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
	targets, why := plan(files, targets, t.Quantity)
	if why != "" {
		problem("unknown_sku", fmt.Sprintf("The tag for %s %s.", t.SKU, why))
		return false, nil
	}
	beds := []bed{{file: file.File, targets: targets, ref: ref}}
	if file.project() {
		beds, err = b.sliceBeds(ctx, file.File, targets, ref)
		var se sliceError
		if errors.As(err, &se) {
			problem("queue_failed", "Slicing failed: "+se.Error())
			return false, nil
		} else if why, refused := refusal(err); refused {
			problem("queue_failed", "Bambuddy refused to slice the file: "+why)
			return false, nil
		} else if err != nil {
			return false, err
		}
	}
	for _, x := range beds {
		earlier := batch
		if x.ref != ref {
			if earlier, err = b.bambuddy.FindBatch(ctx, x.ref); err != nil {
				return false, err
			}
		}
		if ok, err := b.queue(ctx, r, t, x, earlier, problem); !ok || err != nil {
			return false, err
		}
	}
	slog.Info("order line queued", "receipt", r.ID, "transaction", t.ID, "sku", t.SKU, "quantity", t.Quantity, "batches", len(beds))
	return true, nil
}

// queue puts a bed in the queue. batch is what an earlier attempt left, or nil.
// It returns true when nothing is left to do for the bed.
func (b *Bridge) queue(ctx context.Context, r Receipt, t Transaction, x bed, batch *Batch, problem func(kind, msg string)) (bool, error) {
	if batch != nil && batch.Status != "active" {
		return true, nil
	}
	if batch == nil {
		name := fmt.Sprintf("Etsy %d %s", r.ID, strings.TrimSpace(t.SKU))
		if x.copies > 1 {
			name += fmt.Sprintf(" (%d per bed)", x.copies)
		}
		var err error
		batch, err = b.bambuddy.CreateBatch(ctx, BatchCreate{
			Name: name, LibraryFileID: x.file.ID, Plates: x.targets, ExternalSource: externalSource, ExternalRef: x.ref,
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
	} else if !samePlates(batch, x.file, x.targets) {
		problem("queue_failed", "The file for this SKU changed while the order was being queued; queue the rest by hand.")
		return true, nil
	}

	for _, target := range x.targets {
		if hasJobs(batch, target.PlateID) {
			continue
		}
		err := b.bambuddy.Enqueue(ctx, QueueItem{
			LibraryFileID: x.file.ID, BatchID: batch.ID, PlateID: target.PlateID, Quantity: target.Quantity,
			Label: fmt.Sprintf("Etsy %d", r.ID), ManualStart: b.cfg.ManualStart, TargetModel: x.file.SlicedForModel,
		})
		if why, refused := refusal(err); refused {
			problem("queue_failed", "Bambuddy refused the print: "+why)
			return false, nil
		} else if err != nil {
			return false, err
		}
	}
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
