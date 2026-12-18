package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	etsyAPI     = "https://api.etsy.com/v3"
	etsyConnect = "https://www.etsy.com/oauth/connect"
	etsyScope   = "transactions_r" // read orders, nothing else
	pageSize    = 100
	maxPages    = 10
)

var errNeedsLogin = errors.New("no valid Etsy login")

// Receipt is an Etsy order. Only these fields are decoded, so the buyer's name,
// address and messages never get past the JSON parser.
type Receipt struct {
	ID           int64         `json:"receipt_id"`
	Status       string        `json:"status"`
	IsPaid       bool          `json:"is_paid"`
	IsShipped    bool          `json:"is_shipped"`
	Created      int64         `json:"created_timestamp"`
	Transactions []Transaction `json:"transactions"`
}

// Transaction is one order line.
type Transaction struct {
	ID        int64  `json:"transaction_id"`
	ListingID int64  `json:"listing_id"`
	SKU       string `json:"sku"`
	Quantity  int    `json:"quantity"`
	IsDigital bool   `json:"is_digital"`
}

type pendingLogin struct {
	state, verifier string
	expires         time.Time
}

type Etsy struct {
	keystring, secret, redirectURI string
	api                            string
	hc                             *http.Client
	store                          *Store

	mu      sync.Mutex
	access  string
	expires time.Time
	login   pendingLogin
}

func newEtsy(c Config, store *Store) *Etsy {
	return &Etsy{keystring: c.EtsyKeystring, secret: c.EtsySharedSecret, redirectURI: c.EtsyRedirectURI,
		api: etsyAPI, hc: newHTTPClient(), store: store}
}

// AuthURL starts a login (OAuth authorization code with PKCE).
func (e *Etsy) AuthURL() string {
	p := pendingLogin{state: rand.Text(), verifier: rand.Text() + rand.Text(), expires: time.Now().Add(10 * time.Minute)}
	e.mu.Lock()
	e.login = p
	e.mu.Unlock()
	sum := sha256.Sum256([]byte(p.verifier))
	return etsyConnect + "?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {e.keystring},
		"redirect_uri":          {e.redirectURI},
		"scope":                 {etsyScope},
		"state":                 {p.state},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
	}.Encode()
}

// FinishLogin takes the address Etsy redirected the browser to.
func (e *Etsy) FinishLogin(ctx context.Context, pasted string) error {
	u, err := url.Parse(strings.TrimSpace(pasted))
	if err != nil {
		return errors.New("that is not a valid address")
	}
	q := u.Query()

	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.login
	if p.state == "" || time.Now().After(p.expires) {
		return errors.New("this login has expired, start again")
	}
	if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(p.state)) != 1 {
		return errors.New("that address does not belong to this login, start again")
	}
	e.login = pendingLogin{} // single use
	if q.Get("code") == "" {
		return errors.New("Etsy did not grant access")
	}
	if err := e.token(ctx, url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {e.keystring},
		"redirect_uri":  {e.redirectURI},
		"code":          {q.Get("code")},
		"code_verifier": {p.verifier},
	}); err != nil {
		return err
	}

	// Etsy prefixes tokens with the user id, which spares us the shops_r scope.
	userID, err := strconv.ParseInt(strings.SplitN(e.access, ".", 2)[0], 10, 64)
	if err != nil {
		return errors.New("unexpected token format from Etsy")
	}
	var shop struct {
		ShopID int64 `json:"shop_id"`
	}
	if err := e.get(ctx, e.access, fmt.Sprintf("/application/users/%d/shops", userID), nil, &shop); err != nil {
		return fmt.Errorf("look up shop: %w", err)
	}
	if shop.ShopID == 0 {
		return errors.New("this Etsy account has no shop")
	}
	return e.store.Update(func(s *State) {
		s.ShopID = shop.ShopID
		if s.Since.IsZero() {
			s.Since = time.Now().UTC()
		}
	})
}

// token calls the token endpoint and stores the newest refresh token before the
// access token is used. The caller holds e.mu.
func (e *Etsy) token(ctx context.Context, form url.Values) error {
	// Detached: losing the answer could mean losing a rotated refresh token.
	req, err := http.NewRequestWithContext(context.WithoutCancel(ctx), http.MethodPost,
		e.api+"/public/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var t struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if err := doJSON(e.hc, "etsy login", req, &t); err != nil {
		var ae *apiError
		if errors.As(err, &ae) {
			var body struct {
				Error string `json:"error"`
			}
			if json.Unmarshal(ae.Body, &body) == nil && body.Error == "invalid_grant" {
				return errNeedsLogin
			}
		}
		return err
	}
	if t.AccessToken == "" {
		return errors.New("etsy login: answer without access token")
	}
	e.access = t.AccessToken
	e.expires = time.Now().Add(time.Duration(t.ExpiresIn) * time.Second)
	if t.RefreshToken == "" {
		return nil
	}
	return e.store.Update(func(s *State) { s.RefreshToken = t.RefreshToken })
}

func (e *Etsy) accessToken(ctx context.Context) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := e.store.Get()
	if st.RefreshToken == "" || st.ShopID == 0 {
		return "", errNeedsLogin
	}
	if e.access != "" && time.Until(e.expires) > 5*time.Minute {
		return e.access, nil
	}
	err := e.token(ctx, url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {e.keystring},
		"refresh_token": {st.RefreshToken},
	})
	return e.access, err
}

func (e *Etsy) get(ctx context.Context, token, path string, q url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.api+path+"?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("x-api-key", e.keystring+":"+e.secret)
	req.Header.Set("Authorization", "Bearer "+token)
	return doJSON(e.hc, "etsy", req, out)
}

func (e *Etsy) receipts(ctx context.Context, q url.Values) ([]Receipt, error) {
	token, err := e.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	q.Set("limit", strconv.Itoa(pageSize))
	var all []Receipt
	for page := range maxPages {
		q.Set("offset", strconv.Itoa(page*pageSize))
		var r struct {
			Results []Receipt `json:"results"`
		}
		err := e.get(ctx, token, fmt.Sprintf("/application/shops/%d/receipts", e.store.Get().ShopID), q, &r)
		if err != nil {
			var ae *apiError
			if errors.As(err, &ae) && ae.Status == http.StatusUnauthorized {
				e.mu.Lock()
				e.access = "" // refresh on the next poll
				e.mu.Unlock()
			}
			return nil, err
		}
		all = append(all, r.Results...)
		if len(r.Results) < pageSize {
			return all, nil
		}
	}
	return nil, fmt.Errorf("etsy: more than %d orders in one poll", maxPages*pageSize)
}

// OpenReceipts returns the paid, unshipped orders created since the first login.
func (e *Etsy) OpenReceipts(ctx context.Context) ([]Receipt, error) {
	since := e.store.Get().Since.Unix()
	all, err := e.receipts(ctx, url.Values{
		"was_paid": {"true"}, "was_shipped": {"false"}, "was_canceled": {"false"},
		"min_created": {strconv.FormatInt(max(since, 946684800), 10)},
		"sort_on":     {"created"}, "sort_order": {"asc"},
	})
	// Do not depend on the filters alone: a wrong match costs filament.
	var open []Receipt
	for _, r := range all {
		if r.IsPaid && !r.IsShipped && !isCancelled(r) && r.Created >= since {
			open = append(open, r)
		}
	}
	return open, err
}

// CancelledSince returns the orders that were cancelled and changed after t.
func (e *Etsy) CancelledSince(ctx context.Context, t time.Time) ([]Receipt, error) {
	all, err := e.receipts(ctx, url.Values{
		"was_canceled": {"true"}, "min_last_modified": {strconv.FormatInt(t.Unix(), 10)},
	})
	var out []Receipt
	for _, r := range all {
		if isCancelled(r) {
			out = append(out, r)
		}
	}
	return out, err
}

func isCancelled(r Receipt) bool {
	switch strings.ToLower(r.Status) {
	case "canceled", "cancelled", "fully refunded":
		return true
	}
	return false
}
