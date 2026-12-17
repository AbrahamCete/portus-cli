package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/AbrahamCete/portus-cli/internal/portus"
)

type failingOut struct{}

func (failingOut) Write([]byte) (int, error) {
	return 0, errors.New("broken pipe")
}

func newMCPTestServers(t *testing.T, slowCh <-chan struct{}) (*httptest.Server, *httptest.Server) {
	t.Helper()
	pSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if slowCh != nil && (r.URL.Path == "/ubicaciones/" || strings.HasPrefix(r.URL.Path, "/lastData/")) {
			select {
			case <-slowCh:
			case <-r.Context().Done():
				return
			}
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/ubicaciones/":
			_, _ = w.Write([]byte(`[
				{"id":17120,"nombre":"Barcelona","tipoUbicacion":"Puerto","latitud":41.35,"longitud":2.17,"region":"Med","subZona":7},
				{"id":27112,"nombre":"Barcelona","tipoUbicacion":"Localidad","latitud":41.38,"longitud":2.17,"region":"Med","subZona":7}
			]`))
		case r.Method == http.MethodGet && r.URL.Path == "/estaciones/hist/WAVE":
			_, _ = w.Write([]byte(`[{"id":1103,"nombre":"Boya de Bilbao-Vizcaya","latitud":43.40,"longitud":-3.13,"estado":0,"disponible":true,"boya":true,"red":{"nombre":"Red costera"}}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/lastData/station/1103":
			_, _ = w.Write([]byte(`{"fecha":"2026-12-17 11:00:00.0","datos":[{"id":13,"nombreParametro":"Altura Signif. del Oleaje","nombreColumna":"hm0","valor":"162","factor":100.0,"unidad":"m","variable":"WAVE","averia":false}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/puntosMalla/nearest/Wana/17120":
			_, _ = w.Write([]byte(`{"id":712018014,"nombre":"Puerto Barcelona","modelo":"portus","latitud":41.338,"longitud":2.177,"region":"Med"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/predData/portus/WAVE/712018014":
			_, _ = w.Write([]byte(`[
				{"fecha":"2026-12-17 00:00:00.0","tipoDato":"Analisis","datos":[{"nombreParametro":"Hs(m)","variableParametro":"Mar total","valor":"0.25"}]},
				{"fecha":"2026-12-17 13:00:00.0","tipoDato":"Prediccion","datos":[{"nombreParametro":"Hs(m)","variableParametro":"Mar total","valor":"0.30"}]}
			]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	sSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/seastate/harbor/17120/extended":
			_, _ = w.Write([]byte(`{"swell":[{"hm0":"0.61","tp":"4.9","date":"1797505200"}],"wind":[{"vv_md":"12.5","dv_md":"180","date":"1797505200"}]}`))
		case "/seastate/harbor/17120/daily_extended":
			_, _ = w.Write([]byte(`{"1797465600":[{"high_tide1_date":"1797512400","high_tide1_level":"0.185","mt_hm0":"0.76"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(pSrv.Close)
	t.Cleanup(sSrv.Close)
	return pSrv, sSrv
}

const validInitFrame = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"test-client","version":"1.0"}}}`

func TestMCPProtocolAndAuditRegressions(t *testing.T) {
	pSrv, sSrv := newMCPTestServers(t, nil)
	fixedNow := time.Date(2026, 12, 17, 12, 30, 0, 0, time.UTC)
	client := portus.NewClient(
		portus.WithPortusBaseURL(pSrv.URL),
		portus.WithSimoBaseURL(sSrv.URL),
		portus.WithHTTPClient(pSrv.Client()),
		portus.WithRetryDelay(0),
		portus.WithNow(func() time.Time { return fixedNow }),
	)

	input := strings.Join([]string{
		`{bad json`,
		`1e9999`, // M12: valid JSON scalar -> -32600 (not -32700)
		"{\"jsonrpc\":\"2.0\",\"id\":\"\xff\",\"method\":\"ping\"}",   // M12: invalid UTF-8 -> -32700, never echoes 0xFF
		`{"jsonrpc":"2.0","id":99,"method":"tools/list"}`,             // M10: pre-init rejected -> -32600
		`{"jsonrpc":"2.0","id":98,"method":"initialize","params":{}}`, // M10: missing required initialize fields -> -32602
		validInitFrame,
		`{"jsonrpc":"2.0","id":97,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"x"}}}`, // M10: duplicate init -> -32600
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"portus_search_places","arguments":{"query":"barcelona","type":"puerto","limit":1.0}}}`, // M11: integral 1.0 accepted
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"portus_sea_state","arguments":{"place":"17120"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"portus_daily_forecast","arguments":{"place":"17120","days":3}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"portus_hourly_waves","arguments":{"place":"17120","hours":12}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"portus_list_stations","arguments":{"variable":"WAVE","active_only":true}}}`,
		`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"portus_station_observation","arguments":{"station_id":1103,"variables":["WAVE"]}}}`,
		`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"portus_sea_state","arguments":{"PLACE":"17120"}}}`,                                                      // M11: wrong-case key rejected
		`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"portus_station_observation","arguments":{"station_id":1103,"variables":["WAVE"],"variables":[null]}}}`, // M11: duplicate key rejected
		`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"portus_search_places","arguments":{"type":"port"}}}`,                                                   // M11: unadvertised enum rejected
		`{"jsonrpc":"2.0","id":12,"method":"ping","params":1}`,                                                                                                                   // M10: non-object ping params -> -32602
		`{"jsonrpc":"2.0","id":13,"method":"tools/call","params":{"name":"portus_sea_state","arguments":{"place":"barcelona"}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := ServeStdio(context.Background(), client, "0.1.0-test", strings.NewReader(input), &out); err != nil {
		t.Fatalf("ServeStdio returned error: %v", err)
	}
	if bytes.Contains(out.Bytes(), []byte{0xff}) {
		t.Fatalf("M12: invalid UTF-8 byte 0xFF escaped onto MCP stdout")
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	// 20 lines minus 1 silent notification = 19 responses.
	if len(lines) != 19 {
		t.Fatalf("expected 19 responses, got %d:\n%s", len(lines), out.String())
	}

	byID := map[string]map[string]any{}
	var parseErrs, invalidReqs int
	for _, line := range lines {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("invalid JSON response line %q: %v", line, err)
		}
		if m["id"] == nil {
			code := int(m["error"].(map[string]any)["code"].(float64))
			if code == -32700 {
				parseErrs++
			} else if code == -32600 {
				invalidReqs++
			}
			continue
		}
		rawID, _ := json.Marshal(m["id"])
		byID[string(rawID)] = m
	}

	if parseErrs != 2 || invalidReqs != 1 {
		t.Fatalf("expected 2 parse errors (bad json + bad utf-8) and 1 invalid request (1e9999), got parse=%d invalid=%d", parseErrs, invalidReqs)
	}
	if int(byID["99"]["error"].(map[string]any)["code"].(float64)) != -32600 {
		t.Fatalf("M10 pre-init tools/list expected -32600, got %+v", byID["99"])
	}
	if int(byID["98"]["error"].(map[string]any)["code"].(float64)) != -32602 {
		t.Fatalf("M10 empty initialize expected -32602, got %+v", byID["98"])
	}
	if int(byID["97"]["error"].(map[string]any)["code"].(float64)) != -32600 {
		t.Fatalf("M10 duplicate initialize expected -32600, got %+v", byID["97"])
	}
	for _, id := range []string{"3", "4", "5", "6", "7", "8"} {
		res := byID[id]["result"].(map[string]any)
		if isErr, _ := res["isError"].(bool); isErr {
			t.Fatalf("tool call id=%s unexpectedly returned isError: %+v", id, res)
		}
	}
	for _, id := range []string{"9", "10", "11", "12"} {
		if int(byID[id]["error"].(map[string]any)["code"].(float64)) != -32602 {
			t.Fatalf("id=%s expected -32602, got %+v", id, byID[id])
		}
	}
	if amb := byID["13"]["result"].(map[string]any); amb["isError"] != true {
		t.Fatalf("expected ambiguous place isError=true, got %+v", amb)
	}
}

func TestMCPConcurrencyCancelIdleShutdownAndOversize(t *testing.T) {
	t.Run("M9 escaped ID cancel + duplicate in-flight ID rejected + M8 idle shutdown on ctx cancel", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		pSrv, sSrv := newMCPTestServers(t, release)
		client := portus.NewClient(
			portus.WithPortusBaseURL(pSrv.URL),
			portus.WithSimoBaseURL(sSrv.URL),
			portus.WithHTTPClient(pSrv.Client()),
			portus.WithRetryDelay(0),
		)

		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		done := make(chan error, 1)
		go func() {
			done <- ServeStdio(ctx, client, "0.1.0-test", inR, outW)
			_ = outW.Close()
		}()

		dec := json.NewDecoder(outR)
		_, _ = inW.Write([]byte(validInitFrame + "\n"))
		var initResp map[string]any
		if err := dec.Decode(&initResp); err != nil {
			t.Fatalf("init decode failed: %v", err)
		}

		// Launch blocked call with id "a", send duplicate id "\u0061" -> rejected -32600, then cancel via "\u0061".
		_, _ = inW.Write([]byte(`{"jsonrpc":"2.0","id":"a","method":"tools/call","params":{"name":"portus_station_observation","arguments":{"station_id":1103}}}` + "\n"))
		_, _ = inW.Write([]byte(`{"jsonrpc":"2.0","id":"\u0061","method":"tools/call","params":{"name":"portus_station_observation","arguments":{"station_id":1103}}}` + "\n"))

		var dupResp map[string]any
		if err := dec.Decode(&dupResp); err != nil {
			t.Fatalf("duplicate id response missing: %v", err)
		}
		if int(dupResp["error"].(map[string]any)["code"].(float64)) != -32600 {
			t.Fatalf("M9 duplicate escaped ID must return -32600, got %+v", dupResp)
		}

		// Cancel original call using escaped spelling "\u0061", then verify ping answers promptly.
		_, _ = inW.Write([]byte(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"\u0061"}}` + "\n"))
		_, _ = inW.Write([]byte(`{"jsonrpc":"2.0","id":200,"method":"ping"}` + "\n"))
		var pingResp map[string]any
		if err := dec.Decode(&pingResp); err != nil || int(pingResp["id"].(float64)) != 200 {
			t.Fatalf("ping failed: %v %+v", err, pingResp)
		}

		// M8: Cancel context while stdin pipe is STILL OPEN — ServeStdio must return promptly!
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("ServeStdio returned error on clean cancel: %v", err)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("M8: ServeStdio hung on idle open stdin pipe after context cancel")
		}
		_ = inW.Close()
	})

	t.Run("L12 oversized frame returns -32600 and continues serving next ping", func(t *testing.T) {
		var buf bytes.Buffer
		buf.WriteString(strings.Repeat("x", maxFrameBytes+64))
		buf.WriteByte('\n')
		buf.WriteString(`{"jsonrpc":"2.0","id":77,"method":"ping"}` + "\n")

		var out bytes.Buffer
		if err := ServeStdio(context.Background(), portus.NewClient(), "0.1.0-test", &buf, &out); err != nil {
			t.Fatalf("L12 ServeStdio failed on oversized line: %v", err)
		}
		lines := strings.Split(strings.TrimSpace(out.String()), "\n")
		if len(lines) != 2 || !strings.Contains(lines[0], "-32600") || !strings.Contains(lines[1], `"id":77`) {
			t.Fatalf("L12 expected oversize -32600 followed by ping 77, got:\n%s", out.String())
		}
	})

	t.Run("M13 async tool response stdout write error propagates non-nil error", func(t *testing.T) {
		pSrv, sSrv := newMCPTestServers(t, nil)
		client := portus.NewClient(portus.WithPortusBaseURL(pSrv.URL), portus.WithSimoBaseURL(sSrv.URL), portus.WithHTTPClient(pSrv.Client()), portus.WithRetryDelay(0))
		in := strings.NewReader(validInitFrame + "\n" + `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"portus_sea_state","arguments":{"place":"17120"}}}` + "\n")
		if err := ServeStdio(context.Background(), client, "0.1.0-test", in, failingOut{}); err == nil {
			t.Fatal("M13: ServeStdio must return error when stdout write fails")
		}
	})
}
