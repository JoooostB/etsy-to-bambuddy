package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const sliceTimeout = 10 * time.Minute

// bed is one or more runs of the same print, queued as one batch.
type bed struct {
	file    File
	targets []PlateTarget
	ref     string
	copies  int // of the plate on one bed; 0 for a file that was sliced by hand
}

// sliceError is a slice that failed for a reason the user has to look at.
type sliceError string

func (e sliceError) Error() string { return string(e) }

var errBedFull = errors.New("the copies do not fit on one bed")

type plateKey struct{ file, plate int }

// slicedName is how a sliced file is found again. The id in it changes when a new
// version of the project is uploaded.
func slicedName(src File, plate, copies int) string {
	base := src.Filename[:len(src.Filename)-len(".3mf")]
	for len(base) > 200 { // the printer takes 255 bytes
		_, n := utf8.DecodeLastRuneInString(base)
		base = base[:len(base)-n]
	}
	return fmt.Sprintf("%s - plate %d x%d [%d].gcode.3mf", strings.TrimSpace(base), plate, copies, src.ID)
}

// sliceBeds turns runs of the plates of a project into sliced beds, each with as
// many copies as fit. Nothing is queued yet, so a failure leaves no half order.
func (b *Bridge) sliceBeds(ctx context.Context, src File, targets []PlateTarget, ref string) ([]bed, error) {
	var out []bed
	for _, t := range targets {
		plate, key := t.plate(), plateKey{src.ID, t.plate()}
		for left := t.Quantity; left > 0; {
			copies := left
			if most, known := b.fits[key]; known {
				copies = min(copies, most)
			}
			f, err := b.slice(ctx, src, plate, copies)
			if errors.Is(err, errBedFull) && copies > 1 {
				b.fits[key] = copies - 1
				continue
			}
			if err != nil {
				return nil, err
			}
			runs := left / copies
			left -= runs * copies
			// Named after what is on it: the copies go down with every bed of a plate.
			out = append(out, bed{file: f, targets: []PlateTarget{{PlateID: &plate, Quantity: runs}},
				ref: fmt.Sprintf("%s:%dx%d", ref, plate, copies), copies: copies})
		}
	}
	// The plain ref marks the whole line as queued, so that batch comes last.
	slices.Reverse(out)
	out[len(out)-1].ref = ref
	return out, nil
}

// slice returns the file with this many copies of the plate, sliced with the
// settings saved in the project. An earlier result is used again.
func (b *Bridge) slice(ctx context.Context, src File, plate, copies int) (File, error) {
	name := slicedName(src, plate, copies)
	if i := slices.IndexFunc(b.files, func(f File) bool { return f.Filename == name }); i >= 0 {
		return b.files[i], nil
	}
	start := time.Now()
	job, err := b.bambuddy.StartSlice(ctx, src.ID, plate, copies)
	if err != nil {
		return File{}, err
	}
	for {
		s, err := b.bambuddy.SliceJob(ctx, job)
		if err != nil {
			return File{}, err
		}
		switch s.Status {
		case "completed":
			f, err := b.bambuddy.Rename(ctx, s.Result.LibraryFileID, name)
			if err != nil {
				return File{}, err
			}
			b.files = append(b.files, f)
			slog.Info("plate sliced", "file", name, "seconds", int(time.Since(start).Seconds()))
			return f, nil
		case "failed":
			// Bambu Studio's only hint that the bed is full.
			if copies > 1 && strings.Contains(strings.ToLower(s.ErrorDetail), "arrang") {
				return File{}, errBedFull
			}
			why, _, _ := strings.Cut(s.ErrorDetail, "\n")
			return File{}, sliceError(why)
		}
		if time.Since(start) > sliceTimeout {
			return File{}, fmt.Errorf("slicing %s takes longer than %v", name, sliceTimeout)
		}
		b.lastTick.Store(time.Now().Unix()) // busy, not stuck
		select {
		case <-ctx.Done():
			return File{}, ctx.Err()
		case <-time.After(b.sliceWait):
		}
	}
}

type sliceJob struct {
	Status      string `json:"status"`
	ErrorDetail string `json:"error_detail"`
	Result      struct {
		LibraryFileID int `json:"library_file_id"`
	} `json:"result"`
}

type presetRef struct {
	Source string `json:"source"`
	ID     string `json:"id"`
}

type sliceRequest struct {
	Plate       int       `json:"plate"`
	Copies      int       `json:"copies"`
	UseEmbedded bool      `json:"use_embedded_settings"`
	Printer     presetRef `json:"printer_preset"`
	Process     presetRef `json:"process_preset"`
	Filament    presetRef `json:"filament_preset"`
}

// StartSlice slices with the settings in the project. Above one copy Bambuddy
// arranges the bed; a single copy stays where the project has it.
func (b *Bambuddy) StartSlice(ctx context.Context, fileID, plate, copies int) (int, error) {
	p, err := b.plates(ctx, fileID)
	if err != nil {
		return 0, err
	}
	if p.Printer == "" || p.Process == "" {
		return 0, sliceError("the file has no print settings; save it as a project in Bambu Studio")
	}
	var job struct {
		ID int `json:"job_id"`
	}
	err = b.call(ctx, http.MethodPost, fmt.Sprintf("/library/files/%d/slice", fileID), sliceRequest{
		Plate: plate, Copies: copies, UseEmbedded: true,
		// Bambuddy wants presets here too, but does not slice with them.
		Printer: presetRef{"standard", p.Printer}, Process: presetRef{"standard", p.Process},
		Filament: presetRef{"standard", "Generic PLA"},
	}, &job)
	return job.ID, err
}

func (b *Bambuddy) SliceJob(ctx context.Context, id int) (s sliceJob, err error) {
	err = b.call(ctx, http.MethodGet, fmt.Sprintf("/slice-jobs/%d", id), nil, &s)
	return
}

func (b *Bambuddy) Rename(ctx context.Context, fileID int, name string) (f File, err error) {
	err = b.call(ctx, http.MethodPut, fmt.Sprintf("/library/files/%d", fileID), map[string]string{"filename": name}, &f)
	return
}
