package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/AbrahamCete/portus-cli/internal/portus"
)

func newMCPTestServers(t *testing.T, slowCh <-chan struct{}) (*httptest.Server, *httptest.Server) {
	t.Helper()
	pSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if slowCh != nil && r.URL.Path == "/ubicaciones/" {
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
			_, _ = w.Write([]byte(`[{"fecha":"2026-12-17 00:00:00.0","tipoDato":"Analisis","datos":[{"nombreParametro":"Hs(m)","variableParametro":"Mar total","valor":"0.25"}]}]`))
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

func TestMCPProtocolAndTools(t *testing.T) {
	pSrv, sSrv := newMCPTestServers(t, nil)
	client := portus.NewClient(
		portus.WithPortusBaseURL(pSrv.URL),
		portus.WithSimoBaseURL(sSrv.URL),
		portus.WithHTTPClient(pSrv.Client()),
		portus.WithRetryDelay(0),
	)

	input := strings.Join([]string{
		`{bad json`,
		`[1,2,3]`,
		`{"jsonrpc":"1.0","id":1,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":null,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":1.5,"method":"ping"}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"portus_search_places","arguments":{"query":"barcelona","type":"puerto"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"portus_sea_state","arguments":{"place":"17120"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"portus_daily_forecast","arguments":{"place":"17120","days":3}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"portus_hourly_waves","arguments":{"place":"17120","hours":12}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"portus_list_stations","arguments":{"variable":"WAVE","active_only":true}}}`,
		`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"portus_station_observation","arguments":{"station_id":1103,"variables":["WAVE"]}}}`,
		`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"portus_sea_state","arguments":{"place":"barcelona","bogus":true}}}`,
		`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"portus_sea_state","arguments":{"place":null}}}`,
		`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"portus_sea_state","arguments":{"place":"barcelona"}}}`,
		`{"jsonrpc":"2.0","id":12,"method":"unknown/method"}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := ServeStdio(context.Background(), client, "0.1.0-test", strings.NewReader(input), &out); err != nil {
		t.Fatalf("ServeStdio returned error: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	// 18 input lines minus 1 silent notification = 17 responses.
	if len(lines) != 17 {
		t.Fatalf("expected 17 responses, got %d:\n%s", len(lines), out.String())
	}

	byID := map[string]map[string]any{}
	var parseErrCount, invalidReqCount int
	for _, line := range lines {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("invalid JSON response line %q: %v", line, err)
		}
		if errObj, ok := m["error"].(map[string]any); ok {
			code := int(errObj["code"].(float64))
			if m["id"] == nil {
				if code == -32700 {
					parseErrCount++
				} else if code == -32600 {
					invalidReqCount++
				}
				continue
			}
		}
		rawID, _ := json.Marshal(m["id"])
		byID[string(rawID)] = m
	}

	if parseErrCount != 1 || invalidReqCount != 4 {
		t.Fatalf("expected 1 parse error and 4 invalid requests, got parse=%d invalid=%d", parseErrCount, invalidReqCount)
	}

	// id=1: protocolVersion negotiated to 2024-11-05
	initRes := byID["1"]["result"].(map[string]any)
	if initRes["protocolVersion"] != "2024-11-05" {
		t.Fatalf("expected negotiated protocolVersion 2024-11-05, got %v", initRes["protocolVersion"])
	}

	// id=2: 6 read-only tools
	tools := byID["2"]["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 6 {
		t.Fatalf("expected 6 tools, got %d", len(tools))
	}
	for _, rawTool := range tools {
		ann := rawTool.(map[string]any)["annotations"].(map[string]any)
		if ann["readOnlyHint"] != true || ann["destructiveHint"] != false {
			t.Fatalf("tool annotations must be strictly read-only: %+v", ann)
		}
	}

	// id=3..8: all 6 tools succeed with non-error results
	for _, id := range []string{"3", "4", "5", "6", "7", "8"} {
		res := byID[id]["result"].(map[string]any)
		if isErr, _ := res["isError"].(bool); isErr {
			t.Fatalf("tool call id=%s unexpectedly returned isError: %+v", id, res)
		}
	}

	// id=9,10: unknown field and null arg -> -32602
	for _, id := range []string{"9", "10"} {
		errObj := byID[id]["error"].(map[string]any)
		if int(errObj["code"].(float64)) != -32602 {
			t.Fatalf("id=%s expected -32602, got %+v", id, errObj)
		}
	}

	// id=11: ambiguous place -> tool isError=true with candidates
	ambRes := byID["11"]["result"].(map[string]any)
	if isErr, _ := ambRes["isError"].(bool); !isErr {
		t.Fatalf("id=11 expected isError=true for ambiguous place, got %+v", ambRes)
	}
	contentText := ambRes["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(contentText, "ambiguous_place") || !strings.Contains(contentText, "17120") {
		t.Fatalf("expected structured candidates in ambiguous error: %s", contentText)
	}

	// id=12: unknown method -> -32601
	if int(byID["12"]["error"].(map[string]any)["code"].(float64)) != -32601 {
		t.Fatalf("id=12 expected -32601, got %+v", byID["12"])
	}
}

func TestMCPNonBlockingPingAndCancel(t *testing.T) {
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

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- ServeStdio(ctx, client, "0.1.0-test", inR, outW)
		_ = outW.Close()
	}()

	// Launch slow tool call id=100, then immediately send ping id=101, then cancel id=100.
	_, _ = inW.Write([]byte(`{"jsonrpc":"2.0","id":100,"method":"tools/call","params":{"name":"portus_search_places","arguments":{"query":"barcelona"}}}` + "\n"))
	_, _ = inW.Write([]byte(`{"jsonrpc":"2.0","id":101,"method":"ping"}` + "\n"))

	dec := json.NewDecoder(outR)
	var pingResp map[string]any
	if err := dec.Decode(&pingResp); err != nil {
		t.Fatalf("ping did not respond while tool call was blocked: %v", err)
	}
	if int(pingResp["id"].(float64)) != 101 {
		t.Fatalf("expected ping response id=101 first, got %+v", pingResp)
	}

	_, _ = inW.Write([]byte(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":100}}` + "\n"))
	_ = inW.Close()

	if err := <-done; err != nil {
		t.Fatalf("ServeStdio failed after cancel: %v", err)
	}
}
