package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// maxAPIBody is the largest request body the REST API will read.
const maxAPIBody = 1 << 16

// apiHandler serves the REST API used by the Shortcuts app.
type apiHandler struct {
	logf    logFunc
	dry     bool
	timeout time.Duration
}

// mountAPI registers the REST API on mux.
// Every route requires the same bearer token as the MCP endpoint.
func mountAPI(mux *http.ServeMux, token string, h *apiHandler) {
	api := http.NewServeMux()
	api.HandleFunc("GET /api/lamps", h.list)
	api.HandleFunc("POST /api/on", h.power(true))
	api.HandleFunc("POST /api/off", h.power(false))
	api.HandleFunc("POST /api/color", h.color)
	mux.Handle("/api/", requireBearer(token, api))
}

type apiLamp struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

type apiRequest struct {
	Lamps      []string `json:"lamps,omitempty"`
	Color      string   `json:"color,omitempty"`
	Brightness *int     `json:"brightness,omitempty"`
}

type apiResult struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
	Packet  string `json:"packet,omitempty"`
}

type apiCommand struct {
	OK      bool        `json:"ok"`
	DryRun  bool        `json:"dryRun,omitempty"`
	Results []apiResult `json:"results"`
}

func (h *apiHandler) list(w http.ResponseWriter, r *http.Request) {
	names := slices.Sorted(maps.Keys(knownLamps))
	lamps := make([]apiLamp, 0, len(names))
	for _, name := range names {
		lamps = append(lamps, apiLamp{Name: name, Address: knownLamps[name]})
	}
	writeJSON(w, http.StatusOK, struct {
		Lamps []apiLamp `json:"lamps"`
	}{lamps})
}

func (h *apiHandler) power(on bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		in, err := readAPIRequest(w, r)
		if err != nil {
			writeAPIError(w, statusForRead(err), err)
			return
		}
		if in.Color != "" || in.Brightness != nil {
			writeAPIError(w, http.StatusBadRequest, errors.New("this endpoint takes lamps only; POST /api/color sets a color"))
			return
		}
		h.command(w, r, in.Lamps, powerPacket(on))
	}
}

func (h *apiHandler) color(w http.ResponseWriter, r *http.Request) {
	in, err := readAPIRequest(w, r)
	if err != nil {
		writeAPIError(w, statusForRead(err), err)
		return
	}
	if in.Color == "" {
		writeAPIError(w, http.StatusBadRequest, errors.New("missing color (want a color name or RRGGBB hex)"))
		return
	}
	percent := 100
	if in.Brightness != nil {
		percent = *in.Brightness
	}
	payload, err := colorPayload(in.Color, percent)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, err)
		return
	}
	h.command(w, r, in.Lamps, payload)
}

// command resolves lamps and sends payload.
// A bad lamp name is 400.
// A Bluetooth failure that prevents any send is 500.
// If a named lamp cannot be commanded, the status is still 200 and ok is false,
// so the body can say which of several lamps failed.
// Callers have to read ok. HTTP success does not mean every lamp changed.
func (h *apiHandler) command(w http.ResponseWriter, r *http.Request, names []string, payload []byte) {
	lamps, err := resolveLamps(names)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, err)
		return
	}
	body := apiCommand{OK: true, DryRun: h.dry, Results: make([]apiResult, 0, len(lamps))}
	if h.dry {
		for _, l := range lamps {
			body.Results = append(body.Results, apiResult{
				Name:    l.name,
				Address: l.addr,
				OK:      true,
				Packet:  fmt.Sprintf("% x", payload),
			})
		}
		writeJSON(w, http.StatusOK, body)
		return
	}
	outcomes, err := deliver(r.Context(), h.timeout, h.logf, lamps, payload)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, err)
		return
	}
	for _, o := range outcomes {
		result := apiResult{Name: o.lamp.name, Address: o.lamp.addr, OK: o.err == nil}
		if o.err != nil {
			body.OK = false
			result.Error = o.err.Error()
		}
		body.Results = append(body.Results, result)
	}
	writeJSON(w, http.StatusOK, body)
}

// readAPIRequest reads lamps, color, and brightness from the query string,
// then from a JSON or form body when one is present.
// A field in the body replaces the same field from the query.
func readAPIRequest(w http.ResponseWriter, r *http.Request) (apiRequest, error) {
	q := r.URL.Query()
	for key := range q {
		switch key {
		case "lamp", "color", "brightness":
		default:
			return apiRequest{}, apiError{status: http.StatusBadRequest, err: fmt.Errorf("unknown parameter %q", key)}
		}
	}
	in := apiRequest{Lamps: q["lamp"], Color: strings.TrimSpace(q.Get("color"))}
	if b := strings.TrimSpace(q.Get("brightness")); b != "" {
		n, err := strconv.Atoi(b)
		if err != nil {
			return apiRequest{}, apiError{status: http.StatusBadRequest, err: fmt.Errorf("invalid brightness %q", b)}
		}
		in.Brightness = &n
	}

	media := ""
	if ct := r.Header.Get("Content-Type"); ct != "" {
		parsed, _, err := mime.ParseMediaType(ct)
		if err != nil {
			return apiRequest{}, apiError{status: http.StatusBadRequest, err: fmt.Errorf("invalid Content-Type %q", ct)}
		}
		media = parsed
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAPIBody)

	switch media {
	case "":
		var sniff [1]byte
		n, err := r.Body.Read(sniff[:])
		if n > 0 {
			return apiRequest{}, apiError{status: http.StatusUnsupportedMediaType, err: errors.New("set Content-Type: application/json to send a body")}
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return apiRequest{}, readErr(err)
		}
		return in, nil
	case "application/json":
		return mergeJSON(in, r.Body)
	case "application/x-www-form-urlencoded":
		return mergeForm(in, r)
	default:
		return apiRequest{}, apiError{status: http.StatusUnsupportedMediaType, err: fmt.Errorf("unsupported Content-Type %q", media)}
	}
}

func mergeJSON(in apiRequest, body io.Reader) (apiRequest, error) {
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	var parsed apiRequest
	if err := dec.Decode(&parsed); err != nil {
		if errors.Is(err, io.EOF) {
			return in, nil
		}
		return apiRequest{}, readErr(fmt.Errorf("invalid JSON: %w", err))
	}
	if dec.More() {
		return apiRequest{}, apiError{status: http.StatusBadRequest, err: errors.New("invalid JSON: extra data after the object")}
	}
	if parsed.Lamps != nil {
		in.Lamps = parsed.Lamps
	}
	if parsed.Color != "" {
		in.Color = parsed.Color
	}
	if parsed.Brightness != nil {
		in.Brightness = parsed.Brightness
	}
	return in, nil
}

func mergeForm(in apiRequest, r *http.Request) (apiRequest, error) {
	if err := r.ParseForm(); err != nil {
		return apiRequest{}, readErr(fmt.Errorf("invalid form: %w", err))
	}
	for key := range r.PostForm {
		switch key {
		case "lamp", "color", "brightness":
		default:
			return apiRequest{}, apiError{status: http.StatusBadRequest, err: fmt.Errorf("unknown parameter %q", key)}
		}
	}
	if _, ok := r.PostForm["lamp"]; ok {
		in.Lamps = r.PostForm["lamp"]
	}
	if c := r.PostForm.Get("color"); c != "" {
		in.Color = c
	}
	if b := r.PostForm.Get("brightness"); b != "" {
		n, err := strconv.Atoi(strings.TrimSpace(b))
		if err != nil {
			return apiRequest{}, apiError{status: http.StatusBadRequest, err: fmt.Errorf("invalid brightness %q", b)}
		}
		in.Brightness = &n
	}
	return in, nil
}

// apiError is a request-parsing failure with the HTTP status it should use.
type apiError struct {
	status int
	err    error
}

func (e apiError) Error() string { return e.err.Error() }

func (e apiError) Unwrap() error { return e.err }

func statusForRead(err error) int {
	var api apiError
	if errors.As(err, &api) {
		return api.status
	}
	return http.StatusBadRequest
}

// readErr turns a body-reading failure into an apiError.
// A body over maxAPIBody is 413; anything else is 400.
func readErr(err error) error {
	var max *http.MaxBytesError
	if errors.As(err, &max) {
		return apiError{status: http.StatusRequestEntityTooLarge, err: errors.New("request body is too large")}
	}
	return apiError{status: http.StatusBadRequest, err: err}
}

func writeAPIError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, struct {
		Error string `json:"error"`
	}{err.Error()})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
}
