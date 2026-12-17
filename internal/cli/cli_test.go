package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/AbrahamCete/portus-cli/internal/portus"
)

func newTestServers(t *testing.T) (*httptest.Server, *httptest.Server) {
	t.Helper()
	portusSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/ubicaciones/":
			_, _ = w.Write([]byte(`[
				{"id":17120,"nombre":"Barcelona","tipoUbicacion":"Puerto","latitud":41.35,"longitud":2.17,"region":"Med","subZona":7},
				{"id":27112,"nombre":"Barcelona","tipoUbicacion":"Localidad","latitud":41.38,"longitud":2.17,"region":"Med","subZona":7},
				{"id":31102,"nombre":"La Concha \u001b[31m(Donostia)\u001b[0m","tipoUbicacion":"Playa","latitud":43.31,"longitud":-1.99,"region":"Atl","subZona":1}
			]`))
		case r.Method == http.MethodGet && r.URL.Path == "/estaciones/hist/WAVE":
			_, _ = w.Write([]byte(`[
				{"id":1102,"nombre":"Boya de Pasajes","latitud":43.37,"longitud":-1.89,"estado":3,"disponible":false,"boya":true,"red":{"nombre":"Red costera"}},
				{"id":1103,"nombre":"Boya de Bilbao-Vizcaya","latitud":43.40,"longitud":-3.13,"estado":0,"disponible":true,"boya":true,"red":{"nombre":"Red costera"}}
			]`))
		case r.Method == http.MethodPost && r.URL.Path == "/lastData/station/1103":
			_, _ = w.Write([]byte(`{"fecha":"2026-12-17 11:00:00.0","datos":[{"id":13,"nombreParametro":"Altura Signif. del Oleaje","nombreColumna":"hm0","valor":"162","factor":100.0,"unidad":"m","variable":"WAVE","averia":false}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/puntosMalla/nearest/Wana/17120":
			_, _ = w.Write([]byte(`{"id":712018014,"nombre":"Puerto Barcelona","modelo":"portus","latitud":41.338,"longitud":2.177,"region":"Med"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/predData/portus/WAVE/712018014":
			_, _ = w.Write([]byte(`[
				{"fecha":"2026-12-17 00:00:00.0","tipoDato":"Analisis","datos":[{"nombreParametro":"Hs(m)","variableParametro":"Mar total","valor":"0.25"},{"nombreParametro":"Tp(s)","variableParametro":"Mar total","valor":"4.2"},{"nombreParametro":"Vv(m/s)","variableParametro":"VIENTO","valor":"2.5"}]},
				{"fecha":"2026-12-17 01:00:00.0","tipoDato":"Prediccion","datos":[{"nombreParametro":"Hs(m)","variableParametro":"Mar total","valor":"0.30"}]}
			]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	simoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/seastate/harbor/17120/extended":
			_, _ = w.Write([]byte(`{"AirTemp":[{"date":"1797508800","station":"2798","ta":"15.29"}],"temperature":[{"date":"1797505200","station":"1731","ts":"15.6"}],"level":[{"date":"1797510420","nivel":"0.245","station":"3758"}],"swell":[{"tm":"3.5","dmd":"180.0","hm0":"0.61","tp":"4.9","station":"1731","date":"1797505200"}],"wind":[{"date":"1797508800","station":"2798","dv_md":"332","vv_md":"12.672"}],"alert":[{"surf":"1","seaLevel":"1","wind":"1","combined":"1"}]}`))
		case "/seastate/harbor/17120/daily_extended":
			_, _ = w.Write([]byte(`{"1797465600":[{"high_tide1_date":"1797512400","high_tide1_level":"0.185","low_tide1_date":"1797476400","low_tide1_level":"0.013","high_tide2_date":"0","high_tide2_level":"None","low_tide2_date":"0","low_tide2_level":"None","mt_hm0":"0.76","vv_imd":"23.868","vv_dmd":"318","alert_surf":"1","alert_wind":"2"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(portusSrv.Close)
	t.Cleanup(simoSrv.Close)
	return portusSrv, simoSrv
}

func runTestCLI(t *testing.T, portusSrv, simoSrv *httptest.Server, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	client := portus.NewClient(
		portus.WithPortusBaseURL(portusSrv.URL),
		portus.WithSimoBaseURL(simoSrv.URL),
		portus.WithHTTPClient(portusSrv.Client()),
		portus.WithRetryDelay(0),
	)
	app := &App{
		Version: "0.1.0-test",
		Client:  client,
		Stdin:   strings.NewReader(""),
		Stdout:  &stdout,
		Stderr:  &stderr,
		RunMCP: func(ctx context.Context, c *portus.Client, in io.Reader, out io.Writer) error {
			_, _ = io.WriteString(out, "mcp-ok\n")
			return nil
		},
	}
	code := app.Run(context.Background(), args)
	return code, stdout.String(), stderr.String()
}

func TestCLICommandsAndValidation(t *testing.T) {
	pSrv, sSrv := newTestServers(t)

	t.Run("places JSON and human ANSI sanitization", func(t *testing.T) {
		code, out, errOut := runTestCLI(t, pSrv, sSrv, "places", "--search", "concha", "--type", "playa")
		if code != ExitOK || errOut != "" {
			t.Fatalf("code=%d err=%q out=%q", code, errOut, out)
		}
		var resp struct {
			Count  int            `json:"count"`
			Places []portus.Place `json:"places"`
		}
		if err := json.Unmarshal([]byte(out), &resp); err != nil || resp.Count != 1 {
			t.Fatalf("unexpected JSON: %v out=%q", err, out)
		}

		code, out, errOut = runTestCLI(t, pSrv, sSrv, "places", "--search", "concha", "--human")
		if code != ExitOK || errOut != "" {
			t.Fatalf("human places failed: code=%d err=%q", code, errOut)
		}
		if strings.Contains(out, "\x1b[") {
			t.Fatalf("ANSI escape leaked into human output: %q", out)
		}
		if !strings.Contains(out, "La Concha (Donostia)") {
			t.Fatalf("expected sanitized place name in output: %q", out)
		}
	})

	t.Run("status resolves by type or ID and reports ambiguity exit 3", func(t *testing.T) {
		code, _, errOut := runTestCLI(t, pSrv, sSrv, "status", "barcelona")
		if code != ExitNotFound || !strings.Contains(errOut, `"ambiguous_place"`) {
			t.Fatalf("expected exit 3 ambiguous_place, got code=%d err=%q", code, errOut)
		}

		code, out, errOut := runTestCLI(t, pSrv, sSrv, "status", "barcelona", "--type", "puerto")
		if code != ExitOK || errOut != "" {
			t.Fatalf("status failed: code=%d err=%q", code, errOut)
		}
		var state portus.SeaState
		if err := json.Unmarshal([]byte(out), &state); err != nil || state.WaveHeightM == nil || *state.WaveHeightM != 0.61 {
			t.Fatalf("unexpected sea state JSON: %v out=%q", err, out)
		}

		code, out, errOut = runTestCLI(t, pSrv, sSrv, "status", "17120", "--human")
		if code != ExitOK || errOut != "" || !strings.Contains(out, "0.61 m") {
			t.Fatalf("human status failed: code=%d err=%q out=%q", code, errOut, out)
		}
	})

	t.Run("forecast, hourly, stations, station, mcp, version", func(t *testing.T) {
		code, out, errOut := runTestCLI(t, pSrv, sSrv, "forecast", "17120", "--days", "3", "--human")
		if code != ExitOK || errOut != "" || !strings.Contains(out, "0.76 m") {
			t.Fatalf("forecast failed: code=%d err=%q out=%q", code, errOut, out)
		}

		code, out, errOut = runTestCLI(t, pSrv, sSrv, "hourly", "17120", "--hours", "12")
		if code != ExitOK || errOut != "" {
			t.Fatalf("hourly failed: code=%d err=%q", code, errOut)
		}
		var hw portus.HourlyWaves
		if err := json.Unmarshal([]byte(out), &hw); err != nil || len(hw.Hours) != 2 {
			t.Fatalf("unexpected hourly JSON: %v out=%q", err, out)
		}

		code, out, errOut = runTestCLI(t, pSrv, sSrv, "stations", "--var", "WAVE", "--active")
		if code != ExitOK || errOut != "" {
			t.Fatalf("stations failed: code=%d err=%q", code, errOut)
		}
		var stResp struct {
			Count int `json:"count"`
		}
		if err := json.Unmarshal([]byte(out), &stResp); err != nil || stResp.Count != 1 {
			t.Fatalf("unexpected stations JSON: %v out=%q", err, out)
		}

		code, out, errOut = runTestCLI(t, pSrv, sSrv, "station", "1103", "--var", "WAVE")
		if code != ExitOK || errOut != "" {
			t.Fatalf("station failed: code=%d err=%q", code, errOut)
		}
		var obs portus.StationObservation
		if err := json.Unmarshal([]byte(out), &obs); err != nil || len(obs.Readings) != 1 || obs.Readings[0].Value != 1.62 {
			t.Fatalf("unexpected station JSON: %v out=%q", err, out)
		}

		code, out, errOut = runTestCLI(t, pSrv, sSrv, "mcp")
		if code != ExitOK || errOut != "" || strings.TrimSpace(out) != "mcp-ok" {
			t.Fatalf("mcp hook failed: code=%d err=%q out=%q", code, errOut, out)
		}

		code, out, errOut = runTestCLI(t, pSrv, sSrv, "version")
		if code != ExitOK || errOut != "" || !strings.Contains(out, "0.1.0-test") {
			t.Fatalf("version failed: code=%d err=%q out=%q", code, errOut, out)
		}
	})

	t.Run("strict validation rejects bad flags, arity, and non-positive timeout", func(t *testing.T) {
		cases := [][]string{
			{"status"},
			{"status", "17120", "extra"},
			{"status", "17120", "--timeout", "0s"},
			{"status", "17120", "--timeout", "-5s"},
			{"station", "not-a-number"},
			{"places", "--limit", "-1"},
			{"version", "extra"},
			{"unknown-cmd"},
			{"status", "--", "--human"}, // --human after -- is treated as place name (not found -> exit 3, not usage)
		}
		for i, tc := range cases {
			code, _, _ := runTestCLI(t, pSrv, sSrv, tc...)
			want := ExitUsage
			if i == len(cases)-1 {
				want = ExitNotFound
			}
			if code != want {
				t.Fatalf("args %v: got exit %d, want %d", tc, code, want)
			}
		}
	})
}
