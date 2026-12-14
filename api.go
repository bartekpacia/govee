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
// Wrong methods and unknown paths are JSON, same as the other API errors,
// so a client can decode every response from /api the same way.
func mountAPI(mux *http.ServeMux, token string, h *apiHandler) {
	api := http.NewServeMux()
	handle := func(method, path string, fn http.HandlerFunc) {
		api.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != method {
				w.Header().Set("Allow", method)
				writeAPIError(w, http.StatusMethodNotAllowed, fmt.Errorf("method not allowed (want %s)", method))
				return
			}
			fn(w, r)
		})
	}
	handle(http.MethodGet, "/api/lamps", h.list)
	handle(http.MethodPost, "/api/on", h.power(true))
	handle(http.MethodPost, "/api/off", h.power(false))
	handle(http.MethodPost, "/api/color", h.color)
	api.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeAPIError(w, http.StatusNotFound, fmt.Errorf("unknown endpoint %s %s", r.Method, r.URL.Path))
	})
	mux.Handle("/api/", requireBearerJSON(token, api))
}

type apiLamp struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

type apiRequest struct {
	Lamps      []string
	LampsSet   bool // true when the client named lamps, including an empty list
	Color      string
	Brightness *int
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
		names, err := lampNames(in)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, err)
			return
		}
		h.command(w, r, names, powerPacket(on))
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
	names, err := lampNames(in)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, err)
		return
	}
	h.command(w, r, names, payload)
}

// lampNames returns the lamps the client named.
// An omitted list means every lamp. An explicit empty list does not:
// a shortcut that built the array wrong would otherwise change the whole room.
func lampNames(in apiRequest) ([]string, error) {
	if in.LampsSet && len(in.Lamps) == 0 {
		return nil, errors.New("lamps is empty; omit it to use every lamp")
	}
	return in.Lamps, nil
}

// command resolves lamps and sends payload.
// A bad lamp name is 400.
// A Bluetooth failure that prevents any send is 500.
// If a named lamp cannot be commanded, the status is 502 and ok is false.
// The body still lists every lamp, including the ones that changed.
// Shortcuts treats 502 as a failed action, which is what you want when a bulb did not change.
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
	status := http.StatusOK
	if !body.OK {
		status = http.StatusBadGateway
	}
	writeJSON(w, status, body)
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
	_, lampsSet := q["lamp"]
	in := apiRequest{Lamps: q["lamp"], LampsSet: lampsSet, Color: strings.TrimSpace(q.Get("color"))}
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
	// Raw fields so a present empty value is different from an omitted one.
	// "color":"" replaces a query color. An absent color does not.
	var parsed struct {
		Lamps      json.RawMessage `json:"lamps"`
		Color      json.RawMessage `json:"color"`
		Brightness *int            `json:"brightness"`
	}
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
		names, err := decodeStringList(parsed.Lamps, "lamps")
		if err != nil {
			return apiRequest{}, err
		}
		in.Lamps = names
		in.LampsSet = true
	}
	if parsed.Color != nil {
		color, err := decodeString(parsed.Color, "color")
		if err != nil {
			return apiRequest{}, err
		}
		in.Color = color
	}
	if parsed.Brightness != nil {
		in.Brightness = parsed.Brightness
	}
	return in, nil
}

func decodeStringList(raw json.RawMessage, field string) ([]string, error) {
	if string(raw) == "null" {
		return []string{}, nil
	}
	var names []string
	if err := json.Unmarshal(raw, &names); err != nil {
		return nil, apiError{status: http.StatusBadRequest, err: fmt.Errorf("invalid %s: %w", field, err)}
	}
	if names == nil {
		names = []string{}
	}
	return names, nil
}

func decodeString(raw json.RawMessage, field string) (string, error) {
	if string(raw) == "null" {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", apiError{status: http.StatusBadRequest, err: fmt.Errorf("invalid %s: %w", field, err)}
	}
	return s, nil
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
		in.LampsSet = true
	}
	if _, ok := r.PostForm["color"]; ok {
		in.Color = strings.TrimSpace(r.PostForm.Get("color"))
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
