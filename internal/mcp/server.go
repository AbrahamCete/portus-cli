package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AbrahamCete/portus-cli/internal/portus"
)

const (
	defaultProtocolVersion = "2025-06-18"
	maxScannerLineBytes    = 10 << 20
	maxConcurrentToolCalls = 4
	defaultToolTimeout     = 25 * time.Second
)

var supportedProtocolVersions = map[string]bool{
	"2024-11-05": true,
	"2025-06-18": true,
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type toolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint"`
	DestructiveHint bool `json:"destructiveHint"`
	IdempotentHint  bool `json:"idempotentHint"`
	OpenWorldHint   bool `json:"openWorldHint"`
}

type toolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema map[string]any  `json:"inputSchema"`
	Annotations toolAnnotations `json:"annotations"`
}

type toolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolCallResult struct {
	Content []toolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

// ServeStdio runs a strictly read-only MCP JSON-RPC 2.0 server over stdin/stdout.
// Control messages (ping, notifications/cancelled) are handled immediately while
// tool calls execute concurrently on a bounded worker pool.
func ServeStdio(ctx context.Context, client *portus.Client, version string, stdin io.Reader, stdout io.Writer) error {
	if client == nil {
		client = portus.NewClient()
	}
	if version == "" {
		version = "dev"
	}

	scanner := bufio.NewScanner(stdin)
	scanner.Buffer(make([]byte, 64*1024), maxScannerLineBytes)

	var writeMu sync.Mutex
	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	send := func(resp rpcResponse) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return enc.Encode(resp)
	}

	var inflightMu sync.Mutex
	inflight := map[string]context.CancelFunc{}
	sem := make(chan struct{}, maxConcurrentToolCalls)
	var wg sync.WaitGroup
	defer wg.Wait()

	for scanner.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		// Step 1: JSON syntax vs valid non-object JSON.
		var raw map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			var anyVal any
			if json.Unmarshal([]byte(line), &anyVal) == nil {
				if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: expected JSON object"}}); err != nil {
					return err
				}
				continue
			}
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32700, Message: "parse error: " + err.Error()}}); err != nil {
				return err
			}
			continue
		}
		if raw == nil {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: null"}}); err != nil {
				return err
			}
			continue
		}

		// Step 2: JSON-RPC 2.0 envelope validation (-32600).
		var jrpc string
		if err := json.Unmarshal(raw["jsonrpc"], &jrpc); err != nil || jrpc != "2.0" {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: jsonrpc must be \"2.0\""}}); err != nil {
				return err
			}
			continue
		}
		var method string
		if err := json.Unmarshal(raw["method"], &method); err != nil || strings.TrimSpace(method) == "" {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: method must be a non-empty string"}}); err != nil {
				return err
			}
			continue
		}

		idRaw, hasID := raw["id"]
		if !hasID {
			// Notifications NEVER emit a reply.
			if method == "notifications/cancelled" {
				var cparams struct {
					RequestID json.RawMessage `json:"requestId"`
				}
				if json.Unmarshal(raw["params"], &cparams) == nil && len(cparams.RequestID) > 0 {
					key := canonicalID(cparams.RequestID)
					inflightMu.Lock()
					if cancel, ok := inflight[key]; ok {
						cancel()
					}
					inflightMu.Unlock()
				}
			}
			continue
		}

		if !isValidRequestID(idRaw) {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: id must be a string or integer"}}); err != nil {
				return err
			}
			continue
		}

		params := raw["params"]
		switch method {
		case "initialize":
			if err := send(handleInitialize(idRaw, version, params)); err != nil {
				return err
			}
		case "ping":
			if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Result: map[string]any{}}); err != nil {
				return err
			}
		case "tools/list":
			if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Result: map[string]any{"tools": listTools()}}); err != nil {
				return err
			}
		case "tools/call":
			idCopy := append(json.RawMessage(nil), idRaw...)
			paramsCopy := append(json.RawMessage(nil), params...)
			key := canonicalID(idCopy)
			reqCtx, cancel := context.WithCancel(ctx)

			inflightMu.Lock()
			inflight[key] = cancel
			inflightMu.Unlock()

			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() {
					cancel()
					inflightMu.Lock()
					delete(inflight, key)
					inflightMu.Unlock()
				}()

				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-reqCtx.Done():
					return
				}

				resp := handleToolCall(reqCtx, client, idCopy, paramsCopy)
				if reqCtx.Err() != nil {
					return
				}
				_ = send(resp)
			}()
		default:
			if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32601, Message: fmt.Sprintf("method not found: %s", method)}}); err != nil {
				return err
			}
		}
	}

	return scanner.Err()
}

func isValidRequestID(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	if trimmed[0] == '"' {
		var s string
		return json.Unmarshal(trimmed, &s) == nil
	}
	if (trimmed[0] >= '0' && trimmed[0] <= '9') || trimmed[0] == '-' {
		if bytes.ContainsAny(trimmed, ".eE") {
			return false
		}
		_, err := strconv.ParseInt(string(trimmed), 10, 64)
		return err == nil
	}
	return false
}

func canonicalID(raw json.RawMessage) string {
	return string(bytes.TrimSpace(raw))
}

func handleInitialize(id json.RawMessage, version string, rawParams json.RawMessage) rpcResponse {
	var params struct {
		ProtocolVersion string          `json:"protocolVersion"`
		Capabilities    json.RawMessage `json:"capabilities"`
		ClientInfo      json.RawMessage `json:"clientInfo"`
	}
	if len(bytes.TrimSpace(rawParams)) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: " + err.Error()}}
		}
	}
	proto := defaultProtocolVersion
	if supportedProtocolVersions[params.ProtocolVersion] {
		proto = params.ProtocolVersion
	}
	return rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result: map[string]any{
			"protocolVersion": proto,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "portus-cli", "version": version},
		},
	}
}

func listTools() []toolDefinition {
	ro := toolAnnotations{
		ReadOnlyHint:    true,
		DestructiveHint: false,
		IdempotentHint:  true,
		OpenWorldHint:   true,
	}
	return []toolDefinition{
		{
			Name:        "portus_search_places",
			Description: "Search Spain's Puertos del Estado coastal places catalog (48 ports, 241 towns, 627 beaches) with accent-insensitive matching and optional type filtering.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"query": map[string]any{"type": "string", "description": "Optional place name search query (accent-insensitive)."},
					"type":  map[string]any{"type": "string", "enum": []string{"puerto", "localidad", "playa", "harbor", "town", "beach"}, "description": "Optional place type filter."},
					"limit": map[string]any{"type": "integer", "minimum": 0, "maximum": 1000, "description": "Maximum number of results (default 25, 0 for all)."},
				},
			},
			Annotations: ro,
		},
		{
			Name:        "portus_sea_state",
			Description: "Fetch current coastal sea-state conditions (wave height Hs, peak/mean period, wave direction, wind, water/air temperature, sea level, currents, and alerts) from Puertos del Estado SIMO.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"place"},
				"properties": map[string]any{
					"place": map[string]any{"type": "string", "minLength": 1, "description": "Coastal place name or numeric Portus place ID."},
					"type":  map[string]any{"type": "string", "enum": []string{"puerto", "localidad", "playa", "harbor", "town", "beach"}, "description": "Optional type to disambiguate places sharing a name (e.g. Barcelona harbor vs town)."},
				},
			},
			Annotations: ro,
		},
		{
			Name:        "portus_daily_forecast",
			Description: "Fetch multi-day coastal forecast (max wave height, wind, alerts) and high/low tide schedule from Puertos del Estado SIMO.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"place"},
				"properties": map[string]any{
					"place": map[string]any{"type": "string", "minLength": 1, "description": "Coastal place name or numeric Portus place ID."},
					"type":  map[string]any{"type": "string", "enum": []string{"puerto", "localidad", "playa", "harbor", "town", "beach"}, "description": "Optional type to disambiguate place names."},
					"days":  map[string]any{"type": "integer", "minimum": 1, "maximum": 10, "description": "Number of forecast days (default 3)."},
				},
			},
			Annotations: ro,
		},
		{
			Name:        "portus_hourly_waves",
			Description: "Fetch up to 72h of hourly wave height, period, direction, and wind forecast for the nearest Portus numerical wave grid point.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"place"},
				"properties": map[string]any{
					"place": map[string]any{"type": "string", "minLength": 1, "description": "Coastal place name or numeric Portus place ID."},
					"type":  map[string]any{"type": "string", "enum": []string{"puerto", "localidad", "playa", "harbor", "town", "beach"}, "description": "Optional type to disambiguate place names."},
					"hours": map[string]any{"type": "integer", "minimum": 1, "maximum": 168, "description": "Maximum number of hourly points to return (default 24)."},
				},
			},
			Annotations: ro,
		},
		{
			Name:        "portus_list_stations",
			Description: "List Puertos del Estado oceanographic buoys, tide gauges, weather stations, and radars by measured variable.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"variable":    map[string]any{"type": "string", "enum": portus.ValidVariables, "description": "Measured variable (default WAVE)."},
					"active_only": map[string]any{"type": "boolean", "description": "Only include active and available stations."},
					"search":      map[string]any{"type": "string", "description": "Optional accent-insensitive station name or network filter."},
					"limit":       map[string]any{"type": "integer", "minimum": 0, "maximum": 1000, "description": "Maximum number of stations to return (default 50, 0 for all)."},
				},
			},
			Annotations: ro,
		},
		{
			Name:        "portus_station_observation",
			Description: "Fetch the latest scaled sensor readings (dropping faulty or null parameters) from one Puertos del Estado oceanographic station ID.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"station_id"},
				"properties": map[string]any{
					"station_id": map[string]any{"type": "integer", "minimum": 1, "description": "Numeric Puertos del Estado station ID (e.g. 1103)."},
					"variables": map[string]any{
						"type":        "array",
						"items":       map[string]any{"type": "string", "enum": portus.ValidVariables},
						"description": "Optional subset of variables to query (defaults to all 6 variables).",
					},
				},
			},
			Annotations: ro,
		},
	}
}

func decodeStrictArgs(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		trimmed = []byte("{}")
	}
	if trimmed[0] != '{' {
		return errors.New("arguments must be a JSON object")
	}
	var keyCheck map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &keyCheck); err != nil {
		return err
	}
	for k, v := range keyCheck {
		if bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return fmt.Errorf("argument %q must not be null", k)
		}
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("unexpected trailing tokens in arguments")
	}
	return nil
}

func invalidParamsError(id json.RawMessage, msg string) rpcResponse {
	return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid arguments: " + msg}}
}

func toolJSONResponse(id json.RawMessage, payload any, isError bool) rpcResponse {
	b, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32603, Message: "failed to encode tool response"}}
	}
	return rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result: toolCallResult{
			Content: []toolContent{{Type: "text", Text: string(b)}},
			IsError: isError,
		},
	}
}

func mapDomainError(id json.RawMessage, err error) rpcResponse {
	var valErr *portus.ValidationError
	if errors.As(err, &valErr) {
		return invalidParamsError(id, valErr.Message)
	}
	var ambErr *portus.AmbiguousPlaceError
	if errors.As(err, &ambErr) {
		return toolJSONResponse(id, map[string]any{
			"error": map[string]any{
				"code":       "ambiguous_place",
				"message":    ambErr.Error(),
				"candidates": ambErr.Candidates,
			},
		}, true)
	}
	var nfErr *portus.NotFoundError
	if errors.As(err, &nfErr) {
		return toolJSONResponse(id, map[string]any{
			"error": map[string]any{
				"code":    "not_found",
				"message": nfErr.Message,
			},
		}, true)
	}
	var upErr *portus.UpstreamError
	if errors.As(err, &upErr) {
		code := "upstream_error"
		if upErr.Blocked {
			code = "rate_limited"
		}
		return toolJSONResponse(id, map[string]any{
			"error": map[string]any{
				"code":        code,
				"message":     upErr.Error(),
				"status_code": upErr.StatusCode,
				"retry_after": upErr.RetryAfter,
			},
		}, true)
	}
	return toolJSONResponse(id, map[string]any{
		"error": map[string]any{
			"code":    "internal_error",
			"message": err.Error(),
		},
	}, true)
}

func handleToolCall(ctx context.Context, client *portus.Client, id json.RawMessage, rawParams json.RawMessage) rpcResponse {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(rawParams, &params); err != nil || strings.TrimSpace(params.Name) == "" {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid tools/call params"}}
	}

	callCtx, cancel := context.WithTimeout(ctx, defaultToolTimeout)
	defer cancel()

	switch params.Name {
	case "portus_search_places":
		var args struct {
			Query string `json:"query"`
			Type  string `json:"type"`
			Limit *int   `json:"limit"`
		}
		if err := decodeStrictArgs(params.Arguments, &args); err != nil {
			return invalidParamsError(id, err.Error())
		}
		limit := 25
		if args.Limit != nil {
			if *args.Limit < 0 || *args.Limit > 1000 {
				return invalidParamsError(id, "limit must be between 0 and 1000")
			}
			limit = *args.Limit
		}
		places, err := client.SearchPlaces(callCtx, args.Query, args.Type, limit)
		if err != nil {
			return mapDomainError(id, err)
		}
		return toolJSONResponse(id, map[string]any{"count": len(places), "places": places}, false)

	case "portus_sea_state":
		var args struct {
			Place string `json:"place"`
			Type  string `json:"type"`
		}
		if err := decodeStrictArgs(params.Arguments, &args); err != nil {
			return invalidParamsError(id, err.Error())
		}
		if strings.TrimSpace(args.Place) == "" {
			return invalidParamsError(id, "place is required")
		}
		place, err := client.ResolvePlace(callCtx, args.Place, args.Type)
		if err != nil {
			return mapDomainError(id, err)
		}
		state, err := client.SeaState(callCtx, place)
		if err != nil {
			return mapDomainError(id, err)
		}
		return toolJSONResponse(id, state, false)

	case "portus_daily_forecast":
		var args struct {
			Place string `json:"place"`
			Type  string `json:"type"`
			Days  *int   `json:"days"`
		}
		if err := decodeStrictArgs(params.Arguments, &args); err != nil {
			return invalidParamsError(id, err.Error())
		}
		if strings.TrimSpace(args.Place) == "" {
			return invalidParamsError(id, "place is required")
		}
		days := 3
		if args.Days != nil {
			if *args.Days < 1 || *args.Days > 10 {
				return invalidParamsError(id, "days must be between 1 and 10")
			}
			days = *args.Days
		}
		place, err := client.ResolvePlace(callCtx, args.Place, args.Type)
		if err != nil {
			return mapDomainError(id, err)
		}
		forecast, err := client.DailyForecast(callCtx, place, days)
		if err != nil {
			return mapDomainError(id, err)
		}
		return toolJSONResponse(id, forecast, false)

	case "portus_hourly_waves":
		var args struct {
			Place string `json:"place"`
			Type  string `json:"type"`
			Hours *int   `json:"hours"`
		}
		if err := decodeStrictArgs(params.Arguments, &args); err != nil {
			return invalidParamsError(id, err.Error())
		}
		if strings.TrimSpace(args.Place) == "" {
			return invalidParamsError(id, "place is required")
		}
		hours := 24
		if args.Hours != nil {
			if *args.Hours < 1 || *args.Hours > 168 {
				return invalidParamsError(id, "hours must be between 1 and 168")
			}
			hours = *args.Hours
		}
		place, err := client.ResolvePlace(callCtx, args.Place, args.Type)
		if err != nil {
			return mapDomainError(id, err)
		}
		hourly, err := client.HourlyWaves(callCtx, place, hours)
		if err != nil {
			return mapDomainError(id, err)
		}
		return toolJSONResponse(id, hourly, false)

	case "portus_list_stations":
		var args struct {
			Variable   string `json:"variable"`
			ActiveOnly bool   `json:"active_only"`
			Search     string `json:"search"`
			Limit      *int   `json:"limit"`
		}
		if err := decodeStrictArgs(params.Arguments, &args); err != nil {
			return invalidParamsError(id, err.Error())
		}
		variable := args.Variable
		if strings.TrimSpace(variable) == "" {
			variable = "WAVE"
		}
		limit := 50
		if args.Limit != nil {
			if *args.Limit < 0 || *args.Limit > 1000 {
				return invalidParamsError(id, "limit must be between 0 and 1000")
			}
			limit = *args.Limit
		}
		stations, err := client.Stations(callCtx, variable, args.ActiveOnly)
		if err != nil {
			return mapDomainError(id, err)
		}
		if q := portus.FoldText(args.Search); q != "" {
			filtered := make([]portus.Station, 0, len(stations))
			for _, st := range stations {
				if strings.Contains(portus.FoldText(st.Name), q) || strings.Contains(portus.FoldText(st.Network), q) {
					filtered = append(filtered, st)
				}
			}
			stations = filtered
		}
		if limit > 0 && len(stations) > limit {
			stations = stations[:limit]
		}
		normVar, _ := portus.NormalizeVariable(variable)
		return toolJSONResponse(id, map[string]any{"variable": normVar, "count": len(stations), "stations": stations}, false)

	case "portus_station_observation":
		var args struct {
			StationID *int     `json:"station_id"`
			Variables []string `json:"variables"`
		}
		if err := decodeStrictArgs(params.Arguments, &args); err != nil {
			return invalidParamsError(id, err.Error())
		}
		if args.StationID == nil || *args.StationID <= 0 {
			return invalidParamsError(id, "station_id must be a positive integer")
		}
		obs, err := client.StationObservation(callCtx, *args.StationID, args.Variables)
		if err != nil {
			return mapDomainError(id, err)
		}
		return toolJSONResponse(id, obs, false)

	default:
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: fmt.Sprintf("unknown tool: %s", params.Name)}}
	}
}
