package main_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestREST(t *testing.T) {
	mcpURL := startMCP(t, nil, "--dry-run", "mcp", "--listen", "127.0.0.1:0", "--token", token)
	base := strings.TrimSuffix(mcpURL, "/mcp")
	if base+"/mcp" != mcpURL {
		t.Fatalf("listen URL %q does not end in /mcp", mcpURL)
	}

	do := func(t *testing.T, method, rawURL, authorization, contentType, body string) (int, http.Header, []byte) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var rdr io.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, rawURL, rdr)
		if err != nil {
			t.Fatal(err)
		}
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		got, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, resp.Header, got
	}

	bearer := "Bearer " + token

	t.Run("missing token", func(t *testing.T) {
		status, hdr, body := do(t, http.MethodGet, base+"/api/lamps", "", "", "")
		if status != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401", status)
		}
		if !strings.HasPrefix(hdr.Get("WWW-Authenticate"), "Bearer") {
			t.Errorf("WWW-Authenticate = %q, want a Bearer challenge", hdr.Get("WWW-Authenticate"))
		}
		assertJSONError(t, body, "unauthorized")
	})
	t.Run("wrong token", func(t *testing.T) {
		status, _, body := do(t, http.MethodPost, base+"/api/on", "Bearer nope", "", "")
		if status != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401 (body %s)", status, body)
		}
		assertJSONError(t, body, "unauthorized")
	})
	t.Run("scheme is case-insensitive", func(t *testing.T) {
		status, _, _ := do(t, http.MethodGet, base+"/api/lamps", "bearer "+token, "", "")
		if status != http.StatusOK {
			t.Errorf("status = %d, want 200", status)
		}
	})

	t.Run("list lamps", func(t *testing.T) {
		status, hdr, body := do(t, http.MethodGet, base+"/api/lamps", bearer, "", "")
		if status != http.StatusOK {
			t.Fatalf("status = %d, body %s", status, body)
		}
		if hdr.Get("Content-Type") != "application/json" {
			t.Errorf("Content-Type = %q", hdr.Get("Content-Type"))
		}
		if hdr.Get("Cache-Control") != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", hdr.Get("Cache-Control"))
		}
		var got struct {
			Lamps []struct {
				Name    string `json:"name"`
				Address string `json:"address"`
			} `json:"lamps"`
		}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		want := [][2]string{
			{"bathroom", "D4:13:68:00:E3:45"},
			{"drawer", "5C:E7:53:C8:3A:37"},
			{"next to bed", "D4:13:68:00:EE:AF"},
			{"table", "5C:E7:53:C7:2D:2F"},
		}
		if len(got.Lamps) != len(want) {
			t.Fatalf("lamps = %+v, want %d", got.Lamps, len(want))
		}
		for i, w := range want {
			if got.Lamps[i].Name != w[0] || got.Lamps[i].Address != w[1] {
				t.Errorf("lamp %d = %+v, want %s %s", i, got.Lamps[i], w[0], w[1])
			}
		}
	})

	assertCommand := func(t *testing.T, method, rawURL, contentType, reqBody string, wantOK bool, want []apiWant) {
		t.Helper()
		status, _, body := do(t, method, rawURL, bearer, contentType, reqBody)
		if status != http.StatusOK {
			t.Fatalf("status = %d, body %s", status, body)
		}
		var got apiCommandBody
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatalf("decode %s: %v", body, err)
		}
		if got.OK != wantOK || !got.DryRun {
			t.Fatalf("ok = %v dryRun = %v, want ok %v and dryRun true (body %s)", got.OK, got.DryRun, wantOK, body)
		}
		if len(got.Results) != len(want) {
			t.Fatalf("results = %+v, want %d", got.Results, len(want))
		}
		for i, w := range want {
			g := got.Results[i]
			if g.Name != w.name || g.Address != w.address || g.Packet != w.packet || g.OK != wantOK {
				t.Errorf("result %d = %+v, want %+v", i, g, w)
			}
		}
	}

	on := "33 01 01 00 00 00 00 00 00 00 00 00 00 00 00 00 00 00 00 33"
	off := "33 01 00 00 00 00 00 00 00 00 00 00 00 00 00 00 00 00 00 32"
	all := []apiWant{
		{"bathroom", "D4:13:68:00:E3:45", on},
		{"drawer", "5C:E7:53:C8:3A:37", on},
		{"next to bed", "D4:13:68:00:EE:AF", on},
		{"table", "5C:E7:53:C7:2D:2F", on},
	}

	t.Run("turn on every lamp", func(t *testing.T) {
		assertCommand(t, http.MethodPost, base+"/api/on", "", "", true, all)
	})
	t.Run("off by query, name with a space", func(t *testing.T) {
		assertCommand(t, http.MethodPost, base+"/api/off?lamp=next%20to%20bed", "", "", true, []apiWant{
			{"next to bed", "D4:13:68:00:EE:AF", off},
		})
	})
	t.Run("color by JSON, brightness scales it", func(t *testing.T) {
		assertCommand(t, http.MethodPost, base+"/api/color", "application/json",
			`{"color":"red","brightness":50,"lamps":["table"]}`, true, []apiWant{
				{"table", "5C:E7:53:C7:2D:2F", "33 05 0d 80 00 00 00 00 00 00 00 00 00 00 00 00 00 00 00 bb"},
			})
	})
	t.Run("color by query, hex", func(t *testing.T) {
		assertCommand(t, http.MethodPost, base+"/api/color?lamp=drawer&color=ff8000", "", "", true, []apiWant{
			{"drawer", "5C:E7:53:C8:3A:37", "33 05 0d ff 80 00 00 00 00 00 00 00 00 00 00 00 00 00 00 44"},
		})
	})
	t.Run("encoded hash is a hex color", func(t *testing.T) {
		// A raw # in the URL is a fragment and never arrives. %23 does.
		assertCommand(t, http.MethodPost, base+"/api/color?lamp=drawer&color=%23ff8000", "", "", true, []apiWant{
			{"drawer", "5C:E7:53:C8:3A:37", "33 05 0d ff 80 00 00 00 00 00 00 00 00 00 00 00 00 00 00 44"},
		})
	})
	t.Run("omitted color keeps the query", func(t *testing.T) {
		assertCommand(t, http.MethodPost, base+"/api/color?lamp=drawer&color=ff8000", "application/json",
			`{"lamps":["drawer"]}`, true, []apiWant{
				{"drawer", "5C:E7:53:C8:3A:37", "33 05 0d ff 80 00 00 00 00 00 00 00 00 00 00 00 00 00 00 44"},
			})
	})
	t.Run("JSON lamps replace the query", func(t *testing.T) {
		assertCommand(t, http.MethodPost, base+"/api/off?lamp=table", "application/json; charset=utf-8",
			`{"lamps":["drawer"]}`, true, []apiWant{
				{"drawer", "5C:E7:53:C8:3A:37", off},
			})
	})
	t.Run("form body", func(t *testing.T) {
		assertCommand(t, http.MethodPost, base+"/api/color", "application/x-www-form-urlencoded",
			"lamp=drawer&color=blue&brightness=100", true, []apiWant{
				{"drawer", "5C:E7:53:C8:3A:37", "33 05 0d 00 00 ff 00 00 00 00 00 00 00 00 00 00 00 00 00 c4"},
			})
	})
	t.Run("MAC address and duplicates", func(t *testing.T) {
		assertCommand(t, http.MethodPost, base+"/api/on", "application/json",
			`{"lamps":["table","table","5C:E7:53:C7:2D:2F","all"]}`, true, []apiWant{
				{"table", "5C:E7:53:C7:2D:2F", on},
				{"bathroom", "D4:13:68:00:E3:45", on},
				{"drawer", "5C:E7:53:C8:3A:37", on},
				{"next to bed", "D4:13:68:00:EE:AF", on},
			})
	})

	assertAPIError := func(t *testing.T, method, rawURL, contentType, reqBody string, wantStatus int, want string) {
		t.Helper()
		status, _, body := do(t, method, rawURL, bearer, contentType, reqBody)
		if status != wantStatus {
			t.Fatalf("status = %d, want %d (body %s)", status, wantStatus, body)
		}
		var got struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatalf("decode %s: %v", body, err)
		}
		if !strings.Contains(got.Error, want) {
			t.Errorf("error = %q, want it to contain %q", got.Error, want)
		}
	}

	t.Run("unknown lamp", func(t *testing.T) {
		assertAPIError(t, http.MethodPost, base+"/api/on?lamp=kitchen", "", "", http.StatusBadRequest, `unknown lamp "kitchen"`)
	})
	t.Run("brightness 0", func(t *testing.T) {
		assertAPIError(t, http.MethodPost, base+"/api/color", "application/json",
			`{"color":"red","brightness":0}`, http.StatusBadRequest, "invalid brightness 0")
	})
	t.Run("missing color", func(t *testing.T) {
		assertAPIError(t, http.MethodPost, base+"/api/color", "", "", http.StatusBadRequest, "missing color")
	})
	t.Run("empty color replaces the query", func(t *testing.T) {
		assertAPIError(t, http.MethodPost, base+"/api/color?lamp=table&color=red", "application/json",
			`{"color":""}`, http.StatusBadRequest, "missing color")
	})
	t.Run("empty lamps array is an error", func(t *testing.T) {
		assertAPIError(t, http.MethodPost, base+"/api/on", "application/json",
			`{"lamps":[]}`, http.StatusBadRequest, "lamps is empty")
	})
	t.Run("empty lamps array replaces the query", func(t *testing.T) {
		assertAPIError(t, http.MethodPost, base+"/api/on?lamp=table", "application/json",
			`{"lamps":[]}`, http.StatusBadRequest, "lamps is empty")
	})
	t.Run("on rejects a color", func(t *testing.T) {
		assertAPIError(t, http.MethodPost, base+"/api/on?color=red", "", "", http.StatusBadRequest, "POST /api/color")
	})
	t.Run("unknown query parameter", func(t *testing.T) {
		assertAPIError(t, http.MethodPost, base+"/api/off?lamps=table", "", "", http.StatusBadRequest, `unknown parameter "lamps"`)
	})
	t.Run("unknown JSON field", func(t *testing.T) {
		assertAPIError(t, http.MethodPost, base+"/api/color", "application/json",
			`{"colour":"red"}`, http.StatusBadRequest, `unknown field "colour"`)
	})
	t.Run("invalid JSON", func(t *testing.T) {
		assertAPIError(t, http.MethodPost, base+"/api/color", "application/json", `{`, http.StatusBadRequest, "invalid JSON")
	})
	t.Run("extra JSON value", func(t *testing.T) {
		assertAPIError(t, http.MethodPost, base+"/api/off", "application/json", `{}{}`, http.StatusBadRequest, "extra data")
	})
	t.Run("body without a content type", func(t *testing.T) {
		assertAPIError(t, http.MethodPost, base+"/api/on", "", `{"lamps":["table"]}`, http.StatusUnsupportedMediaType, "Content-Type")
	})
	t.Run("unsupported content type", func(t *testing.T) {
		assertAPIError(t, http.MethodPost, base+"/api/on", "text/plain", "on", http.StatusUnsupportedMediaType, "text/plain")
	})
	t.Run("body too large", func(t *testing.T) {
		assertAPIError(t, http.MethodPost, base+"/api/color", "application/json",
			`{"color":"`+strings.Repeat("a", 70_000)+`"}`, http.StatusRequestEntityTooLarge, "too large")
	})
	t.Run("GET is not a way to turn lamps on", func(t *testing.T) {
		status, _, body := do(t, http.MethodGet, base+"/api/on", bearer, "", "")
		if status != http.StatusMethodNotAllowed {
			t.Errorf("status = %d, want 405 (body %s)", status, body)
		}
		assertJSONError(t, body, "method not allowed")
	})
	t.Run("unknown path", func(t *testing.T) {
		status, _, body := do(t, http.MethodPost, base+"/api/brightness", bearer, "", "")
		if status != http.StatusNotFound {
			t.Errorf("status = %d, want 404 (body %s)", status, body)
		}
		assertJSONError(t, body, "unknown endpoint")
	})
	t.Run("wrong method without a token stays 401", func(t *testing.T) {
		status, _, body := do(t, http.MethodGet, base+"/api/on", "", "", "")
		if status != http.StatusUnauthorized {
			t.Errorf("status = %d, want 401 (body %s)", status, body)
		}
		assertJSONError(t, body, "unauthorized")
	})
}

func TestRESTPathOverlap(t *testing.T) {
	cmd := exec.Command(bin, "mcp", "--listen", "127.0.0.1:0", "--path", "/api/lamps", "--token", token)
	cmd.Env = withoutEnv(os.Environ(), "GOVEE_TOKEN")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatal("mcp started with a path that overlaps /api")
	}
	if !strings.Contains(string(out), "overlaps the REST API") {
		t.Errorf("output = %q, want it to mention the overlap", out)
	}
}

func assertJSONError(t *testing.T, body []byte, want string) {
	t.Helper()
	var got struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	if !strings.Contains(got.Error, want) {
		t.Errorf("error = %q, want it to contain %q", got.Error, want)
	}
}

type apiWant struct {
	name, address, packet string
}

type apiCommandBody struct {
	OK      bool `json:"ok"`
	DryRun  bool `json:"dryRun"`
	Results []struct {
		Name    string `json:"name"`
		Address string `json:"address"`
		OK      bool   `json:"ok"`
		Packet  string `json:"packet"`
	} `json:"results"`
}
