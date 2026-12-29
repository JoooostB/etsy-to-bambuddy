package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// world fakes Etsy, Bambuddy and Home Assistant.
type world struct {
	t         *testing.T
	receipts  []map[string]any
	cancelled []map[string]any
	files     []map[string]any
	plates    map[int]int // file id -> number of plates
	batches   []*Batch
	queued    []QueueItem
	events    []Event
	refreshes int
	tokenErr  string // answer of the token endpoint, "" is success
	refuse    string // Bambuddy refuses queue items with this detail
	failAfter int    // Bambuddy answers 500 after this many queue items, 0 is never
	etsyDown  bool
	bedFits   int      // copies the slicer gets on one bed
	sliceFail string   // the slicer fails with this detail
	slices    []string // slices made, as "<file>#<plate>x<copies>"
	jobs      []map[string]any

	store  *Store
	etsy   *Etsy
	bridge *Bridge
	cfg    Config
}

func reply(w http.ResponseWriter, status int, v any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func newWorld(t *testing.T) *world {
	w := &world{t: t, plates: map[int]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v3/public/oauth/token", func(rw http.ResponseWriter, r *http.Request) {
		if w.tokenErr != "" {
			reply(rw, 400, map[string]string{"error": w.tokenErr})
			return
		}
		if r.FormValue("grant_type") == "authorization_code" && (r.FormValue("code") != "good" || len(r.FormValue("code_verifier")) < 43) {
			reply(rw, 400, map[string]string{"error": "invalid_request"})
			return
		}
		w.refreshes++
		reply(rw, 200, map[string]any{"access_token": "42.access", "refresh_token": fmt.Sprintf("42.refresh%d", w.refreshes), "expires_in": 3600})
	})
	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(rw http.ResponseWriter, r *http.Request) {
			if r.Header.Get("x-api-key") != "key:secret" || r.Header.Get("Authorization") != "Bearer 42.access" {
				t.Errorf("%s: wrong credentials", r.URL.Path)
			}
			if w.etsyDown {
				reply(rw, 503, nil)
				return
			}
			h(rw, r)
		}
	}
	mux.HandleFunc("GET /v3/application/users/42/shops", auth(func(rw http.ResponseWriter, _ *http.Request) {
		reply(rw, 200, map[string]any{"shop_id": 7})
	}))
	mux.HandleFunc("GET /v3/application/shops/7/receipts", auth(func(rw http.ResponseWriter, r *http.Request) {
		list := w.receipts
		if r.FormValue("was_canceled") == "true" {
			list = w.cancelled
		}
		var off, lim int
		fmt.Sscan(r.FormValue("offset"), &off)
		fmt.Sscan(r.FormValue("limit"), &lim)
		reply(rw, 200, map[string]any{"results": list[min(off, len(list)):min(off+lim, len(list))]})
	}))
	mux.HandleFunc("GET /api/v1/library/files", func(rw http.ResponseWriter, _ *http.Request) { reply(rw, 200, w.files) })
	mux.HandleFunc("GET /api/v1/library/files/{id}/plates", func(rw http.ResponseWriter, r *http.Request) {
		var id int
		fmt.Sscan(r.PathValue("id"), &id)
		plates := []map[string]int{}
		for i := range w.plates[id] {
			plates = append(plates, map[string]int{"index": i + 1})
		}
		reply(rw, 200, map[string]any{"plates": plates, "embedded_printer": "P1S 0.4", "embedded_process": "0.16mm"})
	})
	mux.HandleFunc("POST /api/v1/library/files/{id}/slice", func(rw http.ResponseWriter, r *http.Request) {
		var in sliceRequest
		_ = json.NewDecoder(r.Body).Decode(&in)
		if !in.UseEmbedded || in.Printer.ID == "" || in.Process.ID == "" || in.Filament.ID == "" {
			t.Errorf("unexpected slice request %+v", in)
		}
		job := map[string]any{"status": "completed"}
		switch {
		case w.sliceFail != "":
			job = map[string]any{"status": "failed", "error_detail": w.sliceFail}
		case in.Copies > w.bedFits:
			job = map[string]any{"status": "failed", "error_detail": "An error occurred when auto-arranging object(s)."}
		default:
			id := 100 + len(w.files)
			w.files = append(w.files, map[string]any{"id": id, "filename": "sliced.gcode.3mf", "file_type": "gcode.3mf", "sliced_for_model": "P1S"})
			w.slices = append(w.slices, fmt.Sprintf("%s#%dx%d", r.PathValue("id"), in.Plate, in.Copies))
			job["result"] = map[string]any{"library_file_id": id}
		}
		w.jobs = append(w.jobs, map[string]any{"status": "running"}, job)
		reply(rw, 202, map[string]any{"job_id": len(w.jobs) - 2})
	})
	mux.HandleFunc("GET /api/v1/slice-jobs/{id}", func(rw http.ResponseWriter, r *http.Request) {
		var id int
		fmt.Sscan(r.PathValue("id"), &id)
		reply(rw, 200, w.jobs[id])
		w.jobs[id] = w.jobs[id+1] // running first, then the outcome
	})
	mux.HandleFunc("PUT /api/v1/library/files/{id}", func(rw http.ResponseWriter, r *http.Request) {
		for _, f := range w.files {
			if fmt.Sprint(f["id"]) == r.PathValue("id") {
				_ = json.NewDecoder(r.Body).Decode(&f)
				reply(rw, 200, f)
			}
		}
	})
	mux.HandleFunc("GET /api/v1/queue/batches", func(rw http.ResponseWriter, r *http.Request) {
		out := []*Batch{}
		for _, b := range w.batches {
			if (r.FormValue("external_ref") == "" || r.FormValue("external_ref") == b.ExternalRef) &&
				(r.FormValue("status") == "" || r.FormValue("status") == b.Status) {
				out = append(out, b)
			}
		}
		reply(rw, 200, out)
	})
	mux.HandleFunc("POST /api/v1/queue/batches", func(rw http.ResponseWriter, r *http.Request) {
		var in BatchCreate
		_ = json.NewDecoder(r.Body).Decode(&in)
		b := &Batch{ID: len(w.batches) + 1, Status: "active", LibraryFileID: in.LibraryFileID, ExternalRef: in.ExternalRef}
		for _, p := range in.Plates {
			b.Plates = append(b.Plates, BatchPlate{PlateID: p.PlateID})
		}
		w.batches = append(w.batches, b)
		reply(rw, 200, b)
	})
	mux.HandleFunc("POST /api/v1/queue/", func(rw http.ResponseWriter, r *http.Request) {
		var in QueueItem
		_ = json.NewDecoder(r.Body).Decode(&in)
		if w.refuse != "" {
			reply(rw, 400, map[string]string{"detail": w.refuse})
			return
		}
		if w.failAfter > 0 && len(w.queued) >= w.failAfter {
			reply(rw, 500, nil)
			return
		}
		w.queued = append(w.queued, in)
		b := w.batches[in.BatchID-1]
		b.Pending += in.Quantity
		for i := range b.Plates {
			if samePlate(b.Plates[i].PlateID, in.PlateID) {
				b.Plates[i].Pending += in.Quantity
			}
		}
		reply(rw, 200, nil)
	})
	mux.HandleFunc("POST /hook", func(_ http.ResponseWriter, r *http.Request) {
		var e Event
		_ = json.NewDecoder(r.Body).Decode(&e)
		w.events = append(w.events, e)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	w.cfg = Config{EtsyKeystring: "key", EtsySharedSecret: "secret", EtsyRedirectURI: "https://localhost/cb",
		BambuddyURL: srv.URL, HAWebhookURL: srv.URL + "/hook", StateDir: t.TempDir(), SKUTagPrefix: "sku:",
		PollInterval: time.Minute, MaxQuantity: 20, ManualStart: true}
	var err error
	if w.store, err = openStore(w.cfg.StateDir); err != nil {
		t.Fatal(err)
	}
	w.restart()
	if err := w.store.Update(func(s *State) { *s = State{RefreshToken: "42.seed", ShopID: 7, Since: time.Unix(1_000_000_000, 0)} }); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *world) restart() {
	w.etsy = newEtsy(w.cfg, w.store)
	w.etsy.api = w.cfg.BambuddyURL + "/v3"
	w.bridge = newBridge(w.cfg, w.etsy, newBambuddy(w.cfg), newNotifier(w.cfg.HAWebhookURL))
	w.bridge.sliceWait = time.Millisecond
}

func (w *world) poll() {
	w.t.Helper()
	if err := w.bridge.Poll(w.t.Context()); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) file(id, plates int, tags ...string) {
	tt := []map[string]string{}
	for _, t := range tags {
		tt = append(tt, map[string]string{"name": t})
	}
	w.files = append(w.files, map[string]any{"id": id, "sliced_for_model": "X1C", "tags": tt})
	w.plates[id] = plates
}

// project adds a file that still has to be sliced.
func (w *world) project(id, plates int, tags ...string) {
	w.file(id, plates, tags...)
	f := w.files[len(w.files)-1]
	f["filename"], f["file_type"] = fmt.Sprintf("Thing %d.3mf", id), "3mf"
}

func tx(id int, sku any, qty int) map[string]any {
	return map[string]any{"transaction_id": id, "listing_id": 900 + id, "sku": sku, "quantity": qty}
}

func receipt(id int, lines ...map[string]any) map[string]any {
	return map[string]any{"receipt_id": id, "status": "paid", "is_paid": true, "is_shipped": false,
		"created_timestamp": 1_500_000_000, "transactions": lines, "name": "Jane Buyer", "buyer_email": "jane@example.com"}
}

func (w *world) kinds() string {
	var k []string
	for _, e := range w.events {
		k = append(k, e.Kind)
	}
	return strings.Join(k, ",")
}

func (w *world) want(queued int, kinds string) {
	w.t.Helper()
	if len(w.queued) != queued || w.kinds() != kinds {
		w.t.Fatalf("queued %d (want %d), events %q (want %q)", len(w.queued), queued, w.kinds(), kinds)
	}
}

func TestQueuesOrderOnce(t *testing.T) {
	w := newWorld(t)
	w.file(1, 1, "toys", "SKU: Vase-Red ")
	w.receipts = append(w.receipts, receipt(10, tx(1, " vase-red", 3)))
	w.poll()
	w.want(1, "")
	q := w.queued[0]
	if q.Quantity != 3 || q.PlateID != nil || !q.ManualStart || q.Label != "Etsy 10" || q.TargetModel != "X1C" || q.LibraryFileID != 1 {
		t.Fatalf("unexpected item %+v", q)
	}
	if w.batches[0].ExternalRef != "10:1" {
		t.Fatal(w.batches[0].ExternalRef)
	}
	w.poll()
	w.restart() // in-memory knowledge gone
	w.poll()
	w.want(1, "")
}

func TestMultiPlateResumesAfterFailure(t *testing.T) {
	w := newWorld(t)
	w.file(1, 3, "sku:a")
	w.receipts = append(w.receipts, receipt(10, tx(1, "a", 2)))
	w.failAfter = 2
	if err := w.bridge.Poll(t.Context()); err == nil {
		t.Fatal("expected an error")
	}
	w.failAfter = 0
	w.restart()
	w.poll()
	w.want(3, "")
	for i, q := range w.queued {
		if q.PlateID == nil || *q.PlateID != i+1 || q.Quantity != 2 {
			t.Fatalf("item %d: %+v", i, q)
		}
	}
	if len(w.batches) != 1 {
		t.Fatal("more than one batch")
	}
}

func TestBatchWithoutItems(t *testing.T) {
	for _, tc := range []struct {
		name         string
		fileID       int
		status, kind string
		queued       int
	}{
		{"resumed", 1, "active", "", 1},
		{"file changed", 99, "active", "queue_failed", 0},
		{"cancelled by hand", 1, "cancelled", "", 0},
		{"completed and cleared", 1, "completed", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.file(1, 1, "sku:a")
			w.receipts = append(w.receipts, receipt(10, tx(1, "a", 1)))
			w.batches = []*Batch{{ID: 1, Status: tc.status, LibraryFileID: tc.fileID, ExternalRef: "10:1", Plates: []BatchPlate{{}}}}
			w.poll()
			w.poll()
			w.want(tc.queued, tc.kind)
		})
	}
}

func TestProblemLinesNotifyOnceAndRecover(t *testing.T) {
	w := newWorld(t)
	w.file(1, 1, "sku:known")
	w.file(2, 1, "sku:double")
	w.file(3, 1, "sku:double")
	w.receipts = append(w.receipts, receipt(10, tx(1, "known", 1), tx(2, "new", 1), tx(3, "double", 1), tx(4, nil, 1), tx(5, "known", 21)))
	w.poll()
	w.poll()
	w.want(1, "unknown_sku,ambiguous_sku,unknown_sku,quantity")
	w.file(4, 1, "sku:new")
	w.poll()
	w.want(2, "unknown_sku,ambiguous_sku,unknown_sku,quantity")
	b, _ := json.Marshal(w.events)
	if strings.Contains(strings.ToLower(string(b)), "jane") {
		t.Fatal("buyer data in a notification")
	}
}

func TestIgnoresOrdersThatNeedNoPrint(t *testing.T) {
	w := newWorld(t)
	w.file(1, 1, "sku:a")
	for i, change := range []map[string]any{
		{"is_paid": false}, {"is_shipped": true}, {"status": "canceled"}, {"status": "fully refunded"}, {"created_timestamp": 999_999_999},
	} {
		r := receipt(10+i, tx(1, "a", 1))
		for k, v := range change {
			r[k] = v
		}
		w.receipts = append(w.receipts, r)
	}
	digital := tx(1, nil, 1)
	digital["is_digital"] = true
	w.receipts = append(w.receipts, receipt(20, digital))
	w.poll()
	w.want(0, "")
}

func TestRefusedPrintIsRetried(t *testing.T) {
	w := newWorld(t)
	w.file(1, 1, "sku:a")
	w.receipts = append(w.receipts, receipt(10, tx(1, "a", 1)))
	w.refuse = "No active printers for model: X1C"
	w.poll()
	w.want(0, "queue_failed")
	if !strings.Contains(w.events[0].Message, w.refuse) {
		t.Fatal(w.events[0].Message)
	}
	w.refuse = ""
	w.poll()
	w.want(1, "queue_failed")
}

func TestCancelledOrderWithPendingPrint(t *testing.T) {
	w := newWorld(t)
	w.batches = []*Batch{{ID: 1, Status: "active", ExternalRef: "10:1", Pending: 1}, {ID: 2, Status: "active", ExternalRef: "11:1"}}
	for _, id := range []int{10, 11, 1} {
		r := receipt(id)
		r["status"] = "canceled"
		w.cancelled = append(w.cancelled, r)
	}
	w.poll()
	w.poll()
	w.want(0, "order_cancelled")
}

func TestPagination(t *testing.T) {
	w := newWorld(t)
	w.file(1, 1, "sku:a")
	for i := range 150 {
		w.receipts = append(w.receipts, receipt(1000+i, tx(i, "a", 1)))
	}
	w.poll()
	w.want(150, "")
}

func TestTickReportsHealth(t *testing.T) {
	w := newWorld(t)
	w.bridge.tick(t.Context())
	w.want(0, "heartbeat")
	w.etsyDown = true
	for range 4 {
		w.bridge.tick(t.Context())
	}
	w.want(0, "heartbeat,error")
	w.etsyDown = false
	w.bridge.tick(t.Context())
	w.etsy.access, w.tokenErr = "", "invalid_grant"
	w.bridge.tick(t.Context())
	w.bridge.tick(t.Context())
	w.want(0, "heartbeat,error,heartbeat,needs_login")

	if !w.bridge.Healthy() {
		t.Fatal("should be healthy")
	}
	w.bridge.lastTick.Store(time.Now().Add(-time.Hour).Unix())
	if w.bridge.Healthy() {
		t.Fatal("should be stuck")
	}
}

func TestRotatedTokenIsStored(t *testing.T) {
	w := newWorld(t)
	w.poll()
	w.poll()
	if w.refreshes != 1 {
		t.Fatalf("%d refreshes", w.refreshes)
	}
	again, err := openStore(w.cfg.StateDir)
	if err != nil || again.Get().RefreshToken != "42.refresh1" || again.Get().ShopID != 7 {
		t.Fatalf("%+v %v", again.Get(), err)
	}
	fi, err := os.Stat(filepath.Join(w.cfg.StateDir, "state.json"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatal(fi.Mode(), err)
	}
}

func TestLoginPage(t *testing.T) {
	w := newWorld(t)
	if err := w.store.Update(func(s *State) { *s = State{} }); err != nil {
		t.Fatal(err)
	}
	wake := make(chan struct{}, 1)
	srv := httptest.NewServer(newHandler(w.bridge, w.etsy, wake))
	defer srv.Close()
	post := func(pasted string, header ...string) (int, string) {
		req, _ := http.NewRequest("POST", srv.URL+"/login", strings.NewReader(url.Values{"url": {pasted}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for i := 0; i < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if _, err := w.etsy.OpenReceipts(t.Context()); err != errNeedsLogin {
		t.Fatal(err)
	}
	resp, err := http.Get(srv.URL + "/login")
	if err != nil || resp.StatusCode != 200 {
		t.Fatal(err)
	}
	resp.Body.Close()
	good := "https://localhost/cb?code=good&state=" + w.etsy.login.state
	if code, _ := post("https://localhost/cb?code=good&state=wrong"); code != 400 {
		t.Fatal("wrong state accepted")
	}
	if code, _ := post(good, "Sec-Fetch-Site", "cross-site"); code != 403 {
		t.Fatal("cross-site post accepted")
	}
	if code, body := post(good); code != 200 {
		t.Fatal(code, body)
	}
	if st := w.store.Get(); st.ShopID != 7 || st.RefreshToken == "" || time.Since(st.Since) > time.Minute || len(wake) != 1 {
		t.Fatalf("%+v", st)
	}
	if code, _ := post(good); code != 400 {
		t.Fatal("login used twice")
	}
	u, _ := url.Parse(w.etsy.AuthURL())
	if q := u.Query(); q.Get("scope") != "transactions_r" || q.Get("code_challenge_method") != "S256" || len(q.Get("code_challenge")) != 43 {
		t.Fatal(u)
	}
}

func TestConfig(t *testing.T) {
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), "ETSY_SHARED_SECRET") {
		t.Fatal(err)
	}
	t.Setenv("ETSY_KEYSTRING", "k")
	t.Setenv("ETSY_SHARED_SECRET", "s")
	c, err := loadConfig()
	if err != nil || c.PollInterval != 5*time.Minute || !c.ManualStart || c.MaxQuantity != 20 {
		t.Fatalf("%+v %v", c, err)
	}
	t.Setenv("POLL_INTERVAL", "1s")
	if _, err := loadConfig(); err == nil {
		t.Fatal("accepted a 1s interval")
	}
}

func TestTagForOnePlate(t *testing.T) {
	w := newWorld(t)
	w.file(1, 6, "sku:U6-21-B#1", "sku:U6-34-R #6", "sku:gone#7")
	w.file(2, 1, "sku:single#1")
	w.receipts = append(w.receipts, receipt(10, tx(1, "U6-34-R", 2), tx(2, "single", 1), tx(3, "gone", 1), tx(4, "U6-21-B#1", 1)))
	w.poll()
	w.restart()
	w.poll()
	if len(w.queued) != 2 {
		t.Fatalf("%+v", w.queued)
	}
	if q := w.queued[0]; q.PlateID == nil || *q.PlateID != 6 || q.Quantity != 2 {
		t.Fatalf("%+v", q)
	}
	if q := w.queued[1]; q.LibraryFileID != 2 || q.PlateID != nil {
		t.Fatalf("%+v", q)
	}
	if !strings.HasPrefix(w.kinds(), "unknown_sku,unknown_sku") {
		t.Fatal(w.kinds())
	}
}

func TestPlatesWithSeveralPieces(t *testing.T) {
	for _, tc := range []struct {
		name   string
		tags   []string
		qty    int
		queued string // plate*runs
		event  string
	}{
		{"one", []string{"sku:a#1", "sku:a#3x2", "sku:a#4X3"}, 1, "1*1", ""},
		{"exact", []string{"sku:a#1", "sku:a#3x2", "sku:a#4X3"}, 2, "3*1", ""},
		{"mixed", []string{"sku:a#1", "sku:a#3x2", "sku:a#4X3"}, 9 + 2, "4*3 3*1", ""},
		{"with a single", []string{"sku:a#1", "sku:a#3x2"}, 5, "3*2 1*1", ""},
		{"no single", []string{"sku:a#3x2"}, 3, "", "unknown_sku"},
		{"same size twice", []string{"sku:a#1", "sku:a#2"}, 1, "", "ambiguous_sku"},
		{"same plate twice", []string{"sku:a#1", "sku:a#1x2"}, 3, "", "ambiguous_sku"},
		{"file and plate", []string{"sku:a", "sku:a#3x2"}, 1, "", "ambiguous_sku"},
		{"no such plate", []string{"sku:a#1", "sku:a#9x2"}, 1, "", "unknown_sku"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.file(1, 4, tc.tags...)
			w.receipts = append(w.receipts, receipt(10, tx(1, "a", tc.qty)))
			w.poll()
			w.restart()
			w.poll()
			var got []string
			for _, q := range w.queued {
				got = append(got, fmt.Sprintf("%d*%d", *q.PlateID, q.Quantity))
			}
			if strings.Join(got, " ") != tc.queued || !strings.HasPrefix(w.kinds(), tc.event) || (tc.event == "") != (w.kinds() == "") {
				t.Fatalf("queued %v, events %q", got, w.kinds())
			}
		})
	}
	w := newWorld(t)
	w.file(1, 2, "sku:a#1")
	w.file(2, 2, "sku:a#2x2")
	w.receipts = append(w.receipts, receipt(10, tx(1, "a", 2)))
	w.poll()
	w.want(0, "ambiguous_sku")
}
