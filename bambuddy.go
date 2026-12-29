package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

const externalSource = "etsy"

type File struct {
	ID             int    `json:"id"`
	Filename       string `json:"filename"`
	FileType       string `json:"file_type"`
	SlicedForModel string `json:"sliced_for_model"`
	Tags           []struct {
		Name string `json:"name"`
	} `json:"tags"`
}

// project reports whether the file is a Bambu Studio project that still has to be
// sliced, as opposed to a print file.
func (f File) project() bool {
	name := strings.ToLower(f.Filename)
	return f.FileType == "3mf" && strings.HasSuffix(name, ".3mf") && !strings.HasSuffix(name, ".gcode.3mf")
}

// PlateTarget says how many runs of a plate an order needs. PlateID is nil for
// a file with a single plate.
type PlateTarget struct {
	PlateID  *int `json:"plate_id"`
	Quantity int  `json:"quantity_target"`
}

func (t PlateTarget) plate() int {
	if t.PlateID == nil {
		return 1
	}
	return *t.PlateID
}

type BatchCreate struct {
	Name           string        `json:"name"`
	LibraryFileID  int           `json:"library_file_id"`
	Plates         []PlateTarget `json:"plates"`
	ExternalSource string        `json:"external_source"`
	ExternalRef    string        `json:"external_ref"`
}

type BatchPlate struct {
	PlateID   *int `json:"plate_id"`
	Pending   int  `json:"pending_count"`
	Printing  int  `json:"printing_count"`
	Completed int  `json:"completed_count"`
	Failed    int  `json:"failed_count"`
	Cancelled int  `json:"cancelled_count"`
	Skipped   int  `json:"skipped_count"`
}

func (p BatchPlate) jobs() int {
	return p.Pending + p.Printing + p.Completed + p.Failed + p.Cancelled + p.Skipped
}

type Batch struct {
	ID            int          `json:"id"`
	Status        string       `json:"status"`
	LibraryFileID int          `json:"library_file_id"`
	ExternalRef   string       `json:"external_ref"`
	Pending       int          `json:"pending_count"`
	Printing      int          `json:"printing_count"`
	Plates        []BatchPlate `json:"plates"`
}

type QueueItem struct {
	LibraryFileID int    `json:"library_file_id"`
	BatchID       int    `json:"batch_id"`
	PlateID       *int   `json:"plate_id,omitempty"`
	Quantity      int    `json:"quantity"`
	Label         string `json:"label"`
	ManualStart   bool   `json:"manual_start"`
	TargetModel   string `json:"target_model,omitempty"`
}

type Bambuddy struct {
	url, apiKey string
	hc          *http.Client
}

func newBambuddy(c Config) *Bambuddy {
	return &Bambuddy{url: strings.TrimRight(c.BambuddyURL, "/") + "/api/v1", apiKey: c.BambuddyAPIKey, hc: newHTTPClient()}
}

func (b *Bambuddy) call(ctx context.Context, method, path string, in, out any) error {
	var body bytes.Buffer
	if in != nil {
		if err := json.NewEncoder(&body).Encode(in); err != nil {
			return err
		}
		ctx = context.WithoutCancel(ctx) // let a write finish during shutdown
	}
	req, err := http.NewRequestWithContext(ctx, method, b.url+path, &body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if b.apiKey != "" {
		req.Header.Set("X-API-Key", b.apiKey)
	}
	return doJSON(b.hc, "bambuddy", req, out)
}

func (b *Bambuddy) Files(ctx context.Context) (files []File, err error) {
	err = b.call(ctx, http.MethodGet, "/library/files?include_root=false", nil, &files)
	return
}

type plateList struct {
	Plates []struct {
		Index int `json:"index"`
	} `json:"plates"`
	Printer string `json:"embedded_printer"`
	Process string `json:"embedded_process"`
}

func (b *Bambuddy) plates(ctx context.Context, fileID int) (r plateList, err error) {
	err = b.call(ctx, http.MethodGet, fmt.Sprintf("/library/files/%d/plates", fileID), nil, &r)
	return
}

// Targets returns what to print for quantity copies of the file: all its plates.
func (b *Bambuddy) Targets(ctx context.Context, fileID, quantity int) ([]PlateTarget, error) {
	r, err := b.plates(ctx, fileID)
	if err != nil {
		return nil, err
	}
	if len(r.Plates) < 2 {
		return []PlateTarget{{Quantity: quantity}}, nil
	}
	var out []PlateTarget
	for _, p := range r.Plates {
		out = append(out, PlateTarget{PlateID: &p.Index, Quantity: quantity})
	}
	return out, nil
}

func (b *Bambuddy) batches(ctx context.Context, q url.Values) (out []Batch, err error) {
	q.Set("external_source", externalSource)
	err = b.call(ctx, http.MethodGet, "/queue/batches?"+q.Encode(), nil, &out)
	return
}

// FindBatch returns nil when there is no batch for this order line.
func (b *Bambuddy) FindBatch(ctx context.Context, ref string) (*Batch, error) {
	all, err := b.batches(ctx, url.Values{"external_ref": {ref}})
	if err != nil {
		return nil, err
	}
	for _, x := range all {
		if x.ExternalRef == ref {
			return &x, nil
		}
	}
	return nil, nil
}

func (b *Bambuddy) ActiveBatches(ctx context.Context) ([]Batch, error) {
	return b.batches(ctx, url.Values{"status": {"active"}})
}

func (b *Bambuddy) CreateBatch(ctx context.Context, in BatchCreate) (*Batch, error) {
	var out Batch
	if err := b.call(ctx, http.MethodPost, "/queue/batches", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (b *Bambuddy) Enqueue(ctx context.Context, in QueueItem) error {
	return b.call(ctx, http.MethodPost, "/queue/", in, nil)
}

// refusal returns Bambuddy's explanation when it rejected a request (4xx), as
// opposed to being unreachable or broken.
func refusal(err error) (string, bool) {
	var ae *apiError
	if !errors.As(err, &ae) || ae.Status/100 != 4 || ae.Status == http.StatusUnauthorized || ae.Status == http.StatusTooManyRequests {
		return "", false
	}
	var body struct {
		Detail any `json:"detail"`
	}
	if json.Unmarshal(ae.Body, &body) == nil {
		if s, ok := body.Detail.(string); ok {
			return s, true
		}
	}
	return ae.Error(), true
}
