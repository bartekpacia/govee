package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAPIReportsLampFailure(t *testing.T) {
	restore := stubLamps(t)
	defer restore()

	sendToLamps = func(context.Context, []lamp, []byte, logFunc) ([]error, error) {
		return []error{nil, errors.New("not found (out of range, or is a phone connected to it?)")}, nil
	}
	h := &apiHandler{logf: func(string, ...any) {}, timeout: time.Second}
	rec := postAPI(t, h, "/api/off?lamp=table&lamp=drawer", "", "")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (body %s)", rec.Code, rec.Body)
	}
	var got apiCommand
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.OK || got.DryRun || len(got.Results) != 2 {
		t.Fatalf("body = %+v, want ok false and two results", got)
	}
	if !got.Results[0].OK || got.Results[0].Name != "table" {
		t.Errorf("table = %+v, want ok", got.Results[0])
	}
	if got.Results[1].OK || got.Results[1].Name != "drawer" || !strings.Contains(got.Results[1].Error, "out of range") {
		t.Errorf("drawer = %+v, want the out-of-range error", got.Results[1])
	}
}

func TestAPIReportsASuccessfulSend(t *testing.T) {
	restore := stubLamps(t)
	defer restore()

	called := false
	sendToLamps = func(context.Context, []lamp, []byte, logFunc) ([]error, error) {
		called = true
		return []error{nil}, nil
	}
	h := &apiHandler{logf: func(string, ...any) {}, timeout: time.Second}
	rec := postAPI(t, h, "/api/on?lamp=table", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", rec.Code, rec.Body)
	}
	if !called {
		t.Fatal("the live send path was not used")
	}
	var got apiCommand
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !got.OK || len(got.Results) != 1 || !got.Results[0].OK {
		t.Fatalf("body = %+v, want one successful lamp", got)
	}
}

func TestAPIReportsBluetoothFailure(t *testing.T) {
	restore := stubLamps(t)
	defer restore()

	sendToLamps = func(context.Context, []lamp, []byte, logFunc) ([]error, error) {
		return nil, errors.New("enable bluetooth adapter: powered off")
	}
	h := &apiHandler{logf: func(string, ...any) {}, timeout: time.Second}
	rec := postAPI(t, h, "/api/on", "", "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (body %s)", rec.Code, rec.Body)
	}
	var got struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.Error, "powered off") {
		t.Fatalf("error = %q, want the adapter failure", got.Error)
	}
}

func stubLamps(t *testing.T) func() {
	t.Helper()
	oldLamps, oldSend := knownLamps, sendToLamps
	knownLamps = map[string]string{
		"table":  "5C:E7:53:C7:2D:2F",
		"drawer": "5C:E7:53:C8:3A:37",
	}
	return func() {
		knownLamps = oldLamps
		sendToLamps = oldSend
	}
}

func postAPI(t *testing.T, h *apiHandler, rawURL, contentType, body string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(http.MethodPost, rawURL, rdr)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	switch {
	case strings.Contains(rawURL, "/api/on"):
		h.power(true)(rec, req)
	case strings.Contains(rawURL, "/api/off"):
		h.power(false)(rec, req)
	default:
		t.Fatalf("unhandled url %s", rawURL)
	}
	return rec
}
