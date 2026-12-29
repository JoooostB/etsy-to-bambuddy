package main

import (
	"fmt"
	"strings"
	"testing"
)

// prints lists the queue as "<ref> plate<plate> <runs>*<copies>".
func (w *world) prints() string {
	var out []string
	for _, q := range w.queued {
		var name string
		for _, f := range w.files {
			if f["id"] == q.LibraryFileID {
				name = f["filename"].(string)
			}
		}
		_, copies, _ := strings.Cut(name, " x")
		copies, _, _ = strings.Cut(copies, " ")
		out = append(out, fmt.Sprintf("%s plate%d %d*%s", w.batches[q.BatchID-1].ExternalRef, *q.PlateID, q.Quantity, copies))
	}
	return strings.Join(out, ", ")
}

func TestSlicesTheOrderedQuantity(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		plates, fits, quantity int
		tags                   []string
		want                   string
	}{
		{"one", 6, 3, 1, []string{"sku:a#2"}, "10:1 plate2 1*1"},
		{"one bed", 6, 3, 3, []string{"sku:a#2"}, "10:1 plate2 1*3"},
		{"full beds", 6, 3, 6, []string{"sku:a#2"}, "10:1 plate2 2*3"},
		{"a bed left over", 6, 3, 8, []string{"sku:a#2"}, "10:1:2x2 plate2 1*2, 10:1 plate2 2*3"},
		{"one per bed", 6, 1, 4, []string{"sku:a#2"}, "10:1 plate2 4*1"},
		{"single plate", 1, 9, 2, []string{"sku:a"}, "10:1 plate1 1*2"},
		{"several parts", 2, 2, 3, []string{"sku:a"},
			"10:1:2x1 plate2 1*1, 10:1:2x2 plate2 1*2, 10:1:1x1 plate1 1*1, 10:1 plate1 1*2"},
		{"plate with two pieces", 1, 9, 6, []string{"sku:a#1x2"}, "10:1 plate1 1*3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.bedFits = tc.fits
			w.project(4, tc.plates, tc.tags...)
			w.receipts = append(w.receipts, receipt(10, tx(1, "a", tc.quantity)))
			w.poll()
			w.restart()
			w.poll()
			if got := w.prints(); got != tc.want {
				t.Fatalf("got  %s\nwant %s", got, tc.want)
			}
			if w.kinds() != "" || w.queued[0].TargetModel != "P1S" {
				t.Fatalf("events %s, item %+v", w.kinds(), w.queued[0])
			}
		})
	}
}

// The next poll finishes the order without a double print or a second slice.
func TestSlicedOrderResumesAfterFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		failAfter, queued int
		refuse            string
	}{
		"nothing queued yet": {refuse: "no printer"},
		"first bed queued":   {failAfter: 1, queued: 1},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.bedFits = 3
			w.project(4, 1, "sku:a")
			w.receipts = append(w.receipts, receipt(10, tx(1, "a", 8)))
			w.failAfter, w.refuse = tc.failAfter, tc.refuse
			_ = w.bridge.Poll(t.Context())
			if len(w.batches) == 0 || len(w.queued) != tc.queued {
				t.Fatalf("%d batches, %d queued", len(w.batches), len(w.queued))
			}
			w.failAfter, w.refuse = 0, ""
			w.restart()
			w.poll()
			if got := w.prints(); got != "10:1:1x2 plate1 1*2, 10:1 plate1 2*3" {
				t.Fatal(got)
			}
			if len(w.slices) != 2 {
				t.Fatal("sliced again: ", w.slices)
			}
		})
	}
}

func TestSlicedFilesAreUsedAgain(t *testing.T) {
	w := newWorld(t)
	w.bedFits = 3
	w.project(4, 1, "sku:a")
	w.receipts = append(w.receipts, receipt(10, tx(1, "a", 2)), receipt(11, tx(2, "a", 2)))
	w.poll()
	w.restart()
	w.receipts = append(w.receipts, receipt(12, tx(3, "a", 2)))
	w.poll()
	w.want(3, "")
	if len(w.slices) != 1 {
		t.Fatal(w.slices)
	}
	// A new upload of the project is a new file, and is sliced again.
	w.files[0]["tags"] = nil
	w.project(5, 1, "sku:a")
	w.receipts = append(w.receipts, receipt(13, tx(4, "a", 2)))
	w.poll()
	if strings.Join(w.slices, " ") != "4#1x2 5#1x2" {
		t.Fatal(w.slices)
	}
}

func TestFailedSliceQueuesNothing(t *testing.T) {
	w := newWorld(t)
	w.bedFits = 3
	w.project(4, 1, "sku:a")
	w.receipts = append(w.receipts, receipt(10, tx(1, "a", 2)))
	w.sliceFail = "The slicer is down\nstdout: noise"
	w.poll()
	w.poll()
	w.want(0, "queue_failed")
	if m := w.events[0].Message; !strings.Contains(m, "The slicer is down") || strings.Contains(m, "noise") {
		t.Fatal(m)
	}
	w.sliceFail = ""
	w.poll()
	w.want(1, "queue_failed")
}

func TestSlicedNameFitsThePrinter(t *testing.T) {
	n := slicedName(File{ID: 12345, Filename: strings.Repeat("é", 125) + ".3mf"}, 12, 20)
	if len(n) > 255 || !strings.HasSuffix(n, "é - plate 12 x20 [12345].gcode.3mf") {
		t.Fatal(len(n), n)
	}
}
