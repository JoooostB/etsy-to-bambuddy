package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

const maxBody = 8 << 20

// apiError is a non-2xx answer. Body is for callers to inspect, and is left out
// of Error() so that nothing from it ends up in the logs by accident.
type apiError struct {
	Service string
	Status  int
	Body    []byte
}

func (e *apiError) Error() string { return fmt.Sprintf("%s answered HTTP %d", e.Service, e.Status) }

func newHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 15 * time.Second,
		// Credentials travel in headers; never carry them to another address.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// doJSON sends the request and decodes a 2xx JSON answer into out (may be nil).
func doJSON(hc *http.Client, service string, req *http.Request, out any) error {
	resp, err := hc.Do(req)
	if err != nil {
		// url.Error contains the full URL, and the webhook URL is a secret.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("%s: %w", service, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return fmt.Errorf("%s: read answer: %w", service, err)
	}
	if len(body) > maxBody {
		return fmt.Errorf("%s: answer larger than %d bytes", service, maxBody)
	}
	if resp.StatusCode/100 != 2 {
		return &apiError{Service: service, Status: resp.StatusCode, Body: body}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("%s: unexpected answer: %w", service, err)
	}
	return nil
}
