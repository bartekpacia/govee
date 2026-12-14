package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/urfave/cli/v3"
)

// minTokenLen is the shortest accepted token.
// It is the length of crypto/rand.Text, which carries 128 bits of randomness.
const minTokenLen = 26

// radio serializes Bluetooth use. BlueZ misbehaves when two commands
// scan or connect at once, and a client may call tools in parallel.
var radio sync.Mutex

// serveMCP serves an MCP endpoint and a REST API that control the lamps.
// It returns when ctx is canceled (interrupt or SIGTERM).
func serveMCP(ctx context.Context, cmd *cli.Command) error {
	token := cmd.String("token")
	if len(token) < minTokenLen {
		return fmt.Errorf("set a token of at least %d characters with --token or GOVEE_TOKEN, e.g. GOVEE_TOKEN=%s",
			minTokenLen, rand.Text())
	}
	path := cmd.String("path")
	if path == "" || !strings.HasPrefix(path, "/") || strings.Contains(path, "?") {
		return fmt.Errorf("invalid path %q (want an absolute path like /mcp)", path)
	}
	if path == "/api" || strings.HasPrefix(path, "/api/") {
		return fmt.Errorf("invalid path %q (it overlaps the REST API under /api)", path)
	}

	logf := logger(cmd)
	dry := cmd.Bool("dry-run")
	timeout := cmd.Duration("timeout")
	server := newMCPServer(logf, dry, timeout)
	var handler http.Handler = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, &mcp.StreamableHTTPOptions{
		// Stateless covers both older clients and the 2026-07-28 protocol,
		// which the streamable transport only speaks when this is set.
		Stateless:    true,
		JSONResponse: true,
		// A reverse proxy on this machine connects over loopback but
		// forwards the public Host header. The SDK would reject that
		// as a DNS-rebinding attempt. The token is still required,
		// and the handler sets no CORS headers.
		DisableLocalhostProtection: true,
	})

	mux := http.NewServeMux()
	mux.Handle(path, requireBearer(token, handler))
	mountAPI(mux, token, &apiHandler{logf: logf, dry: dry, timeout: timeout})
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	ln, err := net.Listen("tcp", cmd.String("listen"))
	if err != nil {
		return err
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()

	fmt.Fprintf(cmd.Root().Writer, "listening on http://%s%s\n", ln.Addr(), path)
	fmt.Fprintf(cmd.Root().Writer, "rest api on http://%s/api\n", ln.Addr())

	select {
	case <-ctx.Done():
		shut, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := srv.Shutdown(shut); err != nil {
			return err
		}
		<-errc
		return nil
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// requireBearer rejects requests without "Authorization: Bearer <token>".
// The denial body is plain text, which is what the MCP endpoint has always returned.
func requireBearer(token string, next http.Handler) http.Handler {
	return requireBearerFn(token, next, func(w http.ResponseWriter) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="govee"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	})
}

// requireBearerJSON is requireBearer with a JSON denial body,
// for the REST API, whose other errors are JSON too.
func requireBearerJSON(token string, next http.Handler) http.Handler {
	return requireBearerFn(token, next, func(w http.ResponseWriter) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="govee"`)
		writeAPIError(w, http.StatusUnauthorized, errors.New("unauthorized"))
	})
}

func requireBearerFn(token string, next http.Handler, deny func(http.ResponseWriter)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, got, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		// Auth schemes are case-insensitive (RFC 9110).
		// The comparison takes constant time, so timing reveals nothing about the token.
		if !strings.EqualFold(scheme, "Bearer") || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			deny(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type lampInput struct {
	Lamps []string `json:"lamps,omitempty" jsonschema:"lamp names, \"all\", or BLE MAC addresses. Omit to use every known lamp."`
}

type colorInput struct {
	Color      string   `json:"color" jsonschema:"a color name (red, green, blue, orange, yellow, purple, pink, cyan, white) or RRGGBB hex, optionally prefixed with #"`
	Brightness *int     `json:"brightness,omitempty" jsonschema:"percent of full brightness, from 1 to 100. Omit for 100. Dims by scaling the color."`
	Lamps      []string `json:"lamps,omitempty" jsonschema:"lamp names, \"all\", or BLE MAC addresses. Omit to use every known lamp."`
}

type scanInput struct {
	Seconds int `json:"seconds,omitempty" jsonschema:"how many seconds to scan, from 1 to 30. Omit for 5."`
}

type mcpTools struct {
	logf    logFunc
	dry     bool
	timeout time.Duration
}

func newMCPServer(logf logFunc, dry bool, timeout time.Duration) *mcp.Server {
	t := &mcpTools{logf: logf, dry: dry, timeout: timeout}
	lamps := strings.Join(slices.Sorted(maps.Keys(knownLamps)), ", ")
	colors := strings.Join(slices.Sorted(maps.Keys(namedColors)), ", ")
	server := mcp.NewServer(&mcp.Implementation{Name: "govee", Version: "0"}, &mcp.ServerOptions{
		Instructions: fmt.Sprintf(
			"Controls Govee H6006 bulbs over Bluetooth. Known lamps: %s. "+
				"Color names: %s. Hex colors such as ff8000 also work. "+
				"Brightness is a percent from 1 to 100 and dims by scaling the color. "+
				"Omitting the lamps argument changes every known lamp. "+
				"A command takes a few seconds, because each one connects over Bluetooth. "+
				"Only one Bluetooth client can be connected to a bulb; the Govee phone app has to be closed. "+
				"list_lamps does not use the radio. scan_lamps does, and reports bulbs that are nearby.",
			lamps, colors,
		),
	})
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_lamps",
		Description: "List the known lamps and their Bluetooth addresses. Does not use the radio or change any lamp.",
	}, t.listLamps)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "scan_lamps",
		Description: "Scan for nearby Govee bulbs and report signal strength. Use this when a lamp does not respond.",
	}, t.scanLamps)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "turn_on",
		Description: "Turn lamps on. Known lamps: " + lamps + ". Omit lamps to turn every lamp on.",
	}, t.turnOn)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "turn_off",
		Description: "Turn lamps off. Known lamps: " + lamps + ". Omit lamps to turn every lamp off.",
	}, t.turnOff)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "set_color",
		Description: "Set the color and brightness of lamps. Color names: " + colors + ". Or RRGGBB hex.",
	}, t.setColor)
	return server
}

func (t *mcpTools) listLamps(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(knownLamps)) {
		fmt.Fprintf(&b, "%s %s\n", name, knownLamps[name])
	}
	return textResult(b.String()), nil, nil
}

func (t *mcpTools) scanLamps(ctx context.Context, _ *mcp.CallToolRequest, in scanInput) (*mcp.CallToolResult, any, error) {
	seconds := in.Seconds
	if seconds == 0 {
		seconds = 5
	}
	if seconds < 1 || seconds > 30 {
		return nil, nil, fmt.Errorf("invalid seconds %d (want 1 to 30)", seconds)
	}
	if t.dry {
		return textResult("dry-run: not scanning\n"), nil, nil
	}
	radio.Lock()
	defer radio.Unlock()
	ctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	devices, err := discover(ctx, time.Duration(seconds)*time.Second)
	if err != nil {
		return nil, nil, err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "ADDRESS\tRSSI\tNAME\tLAMP\n")
	for _, d := range devices {
		name := lampName(d.addr)
		if name == d.addr {
			name = "-"
		}
		fmt.Fprintf(&b, "%s\t%d\t%s\t%s\n", d.addr, d.rssi, d.name, name)
	}
	return textResult(b.String()), nil, nil
}

func (t *mcpTools) turnOn(ctx context.Context, _ *mcp.CallToolRequest, in lampInput) (*mcp.CallToolResult, any, error) {
	return t.send(ctx, in.Lamps, powerPacket(true))
}

func (t *mcpTools) turnOff(ctx context.Context, _ *mcp.CallToolRequest, in lampInput) (*mcp.CallToolResult, any, error) {
	return t.send(ctx, in.Lamps, powerPacket(false))
}

func (t *mcpTools) setColor(ctx context.Context, _ *mcp.CallToolRequest, in colorInput) (*mcp.CallToolResult, any, error) {
	percent := 100
	if in.Brightness != nil {
		percent = *in.Brightness
	}
	payload, err := colorPayload(in.Color, percent)
	if err != nil {
		return nil, nil, err
	}
	return t.send(ctx, in.Lamps, payload)
}

// send delivers payload to the named lamps. With no names, it uses every known lamp.
// In dry-run mode it returns the packets that would be sent.
func (t *mcpTools) send(ctx context.Context, names []string, payload []byte) (*mcp.CallToolResult, any, error) {
	lamps, err := resolveLamps(names)
	if err != nil {
		return nil, nil, err
	}
	if t.dry {
		return textResult(formatPackets(lamps, payload)), nil, nil
	}
	outcomes, err := deliver(ctx, t.timeout, t.logf, lamps, payload)
	if err != nil {
		return nil, nil, err
	}
	var b strings.Builder
	failed := false
	for _, o := range outcomes {
		if o.err != nil {
			failed = true
			fmt.Fprintf(&b, "%s: %s\n", o.lamp.name, o.err)
			continue
		}
		fmt.Fprintf(&b, "%s: ok\n", o.lamp.name)
	}
	res := textResult(b.String())
	res.IsError = failed
	return res, nil, nil
}

func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: text}},
	}
}
