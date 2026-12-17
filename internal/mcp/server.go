package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/AbrahamCete/portus-cli/internal/portus"
)

const (
	defaultProtocolVersion = "2025-06-18"
	maxFrameBytes          = 10 << 20 // 10 MiB per JSON-RPC line
	maxConcurrentToolCalls = 4
	maxInflightToolCalls   = 16
	maxStationID           = 2147483647
	defaultToolTimeout     = 25 * time.Second
	eofDrainTimeout        = 5 * time.Second
)

var supportedProtocolVersions = map[string]bool{
	"2024-11-05": true,
	"2025-06-18": true,
}

var mcpAllowedPlaceTypes = map[string]bool{
	"puerto":    true,
	"localidad": true,
	"playa":     true,
	"harbor":    true,
	"town":      true,
	"beach":     true,
}

var mcpAllowedVariables = map[string]bool{
	"WAVE":       true,
	"WIND":       true,
	"SEA_LEVEL":  true,
	"WATER_TEMP": true,
	"CURRENTS":   true,
	"SALINITY":   true,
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

type readEvent struct {
	line     []byte
	tooLarge bool
	err      error
}

type inflightEntry struct {
	token  uint64
	cancel context.CancelFunc
}

// ServeStdio runs a strictly read-only MCP JSON-RPC 2.0 server over stdin/stdout.
// Control messages (ping, notifications/cancelled) remain responsive while tool calls
// execute on a bounded queue/worker pool, and context cancellation unblocks idle shutdown.
func ServeStdio(ctx context.Context, client *portus.Client, version string, stdin io.Reader, stdout io.Writer) error {
	if client == nil {
		client = portus.NewClient()
	}
	if version == "" {
		version = "dev"
	}

	sessionCtx, sessionCancel := context.WithCancel(ctx)
	defer sessionCancel()

	var writeMu sync.Mutex
	var fatalWriteErr error
	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	send := func(resp rpcResponse) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		if fatalWriteErr != nil {
			return fatalWriteErr
		}
		if err := enc.Encode(resp); err != nil {
			fatalWriteErr = err
			sessionCancel()
			return err
		}
		return nil
	}
	getWriteErr := func() error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return fatalWriteErr
	}

	// Dedicated reader goroutine allows immediate SIGTERM/ctx shutdown even when stdin is idle (M8).
	events := make(chan readEvent, 1)
	go readFrames(sessionCtx, stdin, events)

	var inflightMu sync.Mutex
	inflight := map[string]inflightEntry{}
	var tokenSeq atomic.Uint64
	sem := make(chan struct{}, maxConcurrentToolCalls)
	var wg sync.WaitGroup
	initialized := false

	waitWorkers := func(drain time.Duration) {
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		if drain <= 0 {
			sessionCancel()
			<-done
			return
		}
		timer := time.NewTimer(drain)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
			sessionCancel()
			<-done
		}
	}

	for {
		var ev readEvent
		var ok bool
		select {
		case <-sessionCtx.Done():
			waitWorkers(0)
			if err := getWriteErr(); err != nil {
				return err
			}
			return nil
		case ev, ok = <-events:
			if !ok {
				// Stdin reached EOF: allow a bounded drain window for accepted calls (M7).
				waitWorkers(eofDrainTimeout)
				return getWriteErr()
			}
		}

		if ev.err != nil {
			waitWorkers(0)
			if werr := getWriteErr(); werr != nil {
				return werr
			}
			return ev.err
		}
		if ev.tooLarge {
			if err := send(rpcResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &rpcError{Code: -32600, Message: fmt.Sprintf("invalid request: frame exceeds %d-byte limit", maxFrameBytes)},
			}); err != nil {
				waitWorkers(0)
				return err
			}
			continue
		}

		trimmed := bytes.TrimSpace(ev.line)
		if len(trimmed) == 0 {
			continue
		}

		// Step 1: Reject invalid UTF-8 before parsing so raw invalid bytes never echo to stdout (M12).
		if !utf8.Valid(trimmed) {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32700, Message: "parse error: invalid UTF-8"}}); err != nil {
				waitWorkers(0)
				return err
			}
			continue
		}

		// Step 2: Distinguish syntax errors (-32700) from valid JSON non-objects (-32600) using syntax-only json.Valid (M12).
		if !json.Valid(trimmed) {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32700, Message: "parse error: malformed JSON"}}); err != nil {
				waitWorkers(0)
				return err
			}
			continue
		}
		if trimmed[0] != '{' {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: expected JSON object"}}); err != nil {
				waitWorkers(0)
				return err
			}
			continue
		}

		raw, err := parseObjectNoDuplicateKeys(trimmed)
		if err != nil {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: " + err.Error()}}); err != nil {
				waitWorkers(0)
				return err
			}
			continue
		}

		// Step 3: JSON-RPC 2.0 envelope validation (-32600).
		var jrpc string
		if rawJrpc, ok := raw["jsonrpc"]; !ok || json.Unmarshal(rawJrpc, &jrpc) != nil || jrpc != "2.0" {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: jsonrpc must be \"2.0\""}}); err != nil {
				waitWorkers(0)
				return err
			}
			continue
		}
		var method string
		if rawMethod, ok := raw["method"]; !ok || json.Unmarshal(rawMethod, &method) != nil || strings.TrimSpace(method) == "" {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: method must be a non-empty string"}}); err != nil {
				waitWorkers(0)
				return err
			}
			continue
		}

		idRaw, hasID := raw["id"]
		if !hasID {
			// Notifications NEVER emit a reply.
			if method == "notifications/cancelled" {
				if p, ok := raw["params"]; ok {
					var cparams struct {
						RequestID json.RawMessage `json:"requestId"`
					}
					if json.Unmarshal(p, &cparams) == nil && len(cparams.RequestID) > 0 {
						if key, ok := canonicalRequestID(cparams.RequestID); ok {
							inflightMu.Lock()
							if entry, exists := inflight[key]; exists {
								entry.cancel()
							}
							inflightMu.Unlock()
						}
					}
				}
			}
			continue
		}

		idKey, validID := canonicalRequestID(idRaw)
		if !validID {
			if err := send(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: -32600, Message: "invalid request: id must be a string or integer"}}); err != nil {
				waitWorkers(0)
				return err
			}
			continue
		}

		params, hasParams := raw["params"]
		switch method {
		case "initialize":
			if initialized {
				if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: "invalid request: server already initialized"}}); err != nil {
					waitWorkers(0)
					return err
				}
				continue
			}
			resp, okInit := handleInitialize(idRaw, version, params, hasParams)
			if okInit {
				initialized = true
			}
			if err := send(resp); err != nil {
				waitWorkers(0)
				return err
			}

		case "ping":
			if hasParams {
				if err := validateEmptyObjectParams(params); err != nil {
					if serr := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32602, Message: "invalid ping params: " + err.Error()}}); serr != nil {
						waitWorkers(0)
						return serr
					}
					continue
				}
			}
			if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Result: map[string]any{}}); err != nil {
				waitWorkers(0)
				return err
			}

		case "tools/list":
			if !initialized {
				if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: "invalid request: server not initialized"}}); err != nil {
					waitWorkers(0)
					return err
				}
				continue
			}
			if hasParams {
				if err := validateToolsListParams(params); err != nil {
					if serr := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32602, Message: "invalid tools/list params: " + err.Error()}}); serr != nil {
						waitWorkers(0)
						return serr
					}
					continue
				}
			}
			if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Result: map[string]any{"tools": listTools()}}); err != nil {
				waitWorkers(0)
				return err
			}

		case "tools/call":
			if !initialized {
				if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: "invalid request: server not initialized"}}); err != nil {
					waitWorkers(0)
					return err
				}
				continue
			}
			if !hasParams {
				if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: missing params"}}); err != nil {
					waitWorkers(0)
					return err
				}
				continue
			}

			// Bound total in-flight work and reject duplicate active IDs before spawning (M7, M9).
			reqCtx, cancel := context.WithTimeout(sessionCtx, defaultToolTimeout)
			tok := tokenSeq.Add(1)

			inflightMu.Lock()
			if _, dup := inflight[idKey]; dup {
				inflightMu.Unlock()
				cancel()
				if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32600, Message: "invalid request: duplicate in-flight request id"}}); err != nil {
					waitWorkers(0)
					return err
				}
				continue
			}
			if len(inflight) >= maxInflightToolCalls {
				inflightMu.Unlock()
				cancel()
				if err := send(rpcResponse{JSONRPC: "2.0", ID: idRaw, Error: &rpcError{Code: -32000, Message: "server busy: too many concurrent tool calls"}}); err != nil {
					waitWorkers(0)
					return err
				}
				continue
			}
			inflight[idKey] = inflightEntry{token: tok, cancel: cancel}
			inflightMu.Unlock()

			idCopy := append(json.RawMessage(nil), idRaw...)
			paramsCopy := append(json.RawMessage(nil), params...)

			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() {
					cancel()
					inflightMu.Lock()
					if cur, exists := inflight[idKey]; exists && cur.token == tok {
						delete(inflight, idKey)
					}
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
				waitWorkers(0)
				return err
			}
		}
	}
}

// readFrames reads newline-delimited frames with a bounded memory cap (maxFrameBytes).
// An oversized line is drained cleanly to the next newline and reported as tooLarge so
// the stream continues serving subsequent valid frames (L12).
func readFrames(ctx context.Context, r io.Reader, out chan<- readEvent) {
	defer close(out)
	br := bufio.NewReaderSize(r, 64*1024)
	var buf bytes.Buffer

	for {
		buf.Reset()
		tooLarge := false
		for {
			chunk, err := br.ReadSlice('\n')
			if errors.Is(err, bufio.ErrBufferFull) {
				if !tooLarge {
					if buf.Len()+len(chunk) > maxFrameBytes {
						tooLarge = true
						buf.Reset()
					} else {
						buf.Write(chunk)
					}
				}
				continue
			}
			if !tooLarge {
				if buf.Len()+len(chunk) > maxFrameBytes {
					tooLarge = true
					buf.Reset()
				} else {
					buf.Write(chunk)
				}
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					if tooLarge {
						select {
						case out <- readEvent{tooLarge: true}:
						case <-ctx.Done():
						}
					} else if buf.Len() > 0 {
						line := append([]byte(nil), buf.Bytes()...)
						select {
						case out <- readEvent{line: line}:
						case <-ctx.Done():
						}
					}
					return
				}
				select {
				case out <- readEvent{err: err}:
				case <-ctx.Done():
				}
				return
			}
			// Completed one newline-terminated line.
			ev := readEvent{tooLarge: tooLarge}
			if !tooLarge {
				ev.line = append([]byte(nil), buf.Bytes()...)
			}
			select {
			case out <- ev:
			case <-ctx.Done():
				return
			}
			break
		}
	}
}

// canonicalRequestID validates and decodes a JSON-RPC request ID into a type-tagged
// canonical lookup key ("s:<str>" or "n:<int64>"), eliminating JSON escape / -0 aliasing (M9).
func canonicalRequestID(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return "", false
		}
		return "s:" + s, true
	}
	if (trimmed[0] >= '0' && trimmed[0] <= '9') || trimmed[0] == '-' {
		if bytes.ContainsAny(trimmed, ".eE") {
			return "", false
		}
		n, err := strconv.ParseInt(string(trimmed), 10, 64)
		if err != nil {
			return "", false
		}
		return "n:" + strconv.FormatInt(n, 10), true
	}
	return "", false
}

// parseObjectNoDuplicateKeys decodes a JSON object strictly, rejecting duplicate member names (M11).
func parseObjectNoDuplicateKeys(raw []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, errors.New("expected JSON object")
	}
	fields := make(map[string]json.RawMessage)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("expected string key")
		}
		if _, exists := fields[key]; exists {
			return nil, fmt.Errorf("duplicate key %q", key)
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, err
		}
		fields[key] = val
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := endTok.(json.Delim); !ok || delim != '}' {
		return nil, errors.New("unterminated JSON object")
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, errors.New("unexpected trailing tokens")
	}
	return fields, nil
}

func validateEmptyObjectParams(raw json.RawMessage) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("params must be a JSON object")
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return err
	}
	for k := range fields {
		if k != "_meta" {
			return fmt.Errorf("unexpected parameter %q", k)
		}
	}
	return nil
}

func validateToolsListParams(raw json.RawMessage) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("params must be a JSON object")
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return err
	}
	for k, v := range fields {
		switch k {
		case "_meta":
		case "cursor":
			var s string
			if err := json.Unmarshal(v, &s); err != nil {
				return errors.New("cursor must be a string")
			}
		default:
			return fmt.Errorf("unexpected parameter %q", k)
		}
	}
	return nil
}

func handleInitialize(id json.RawMessage, version string, rawParams json.RawMessage, hasParams bool) (rpcResponse, bool) {
	if !hasParams {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: params object is required"}}, false
	}
	trimmed := bytes.TrimSpace(rawParams)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: expected JSON object"}}, false
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: " + err.Error()}}, false
	}

	rawProto, okProto := fields["protocolVersion"]
	var protoReq string
	if !okProto || json.Unmarshal(rawProto, &protoReq) != nil || strings.TrimSpace(protoReq) == "" {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: protocolVersion must be a non-empty string"}}, false
	}

	rawCaps, okCaps := fields["capabilities"]
	if !okCaps || len(bytes.TrimSpace(rawCaps)) == 0 || bytes.TrimSpace(rawCaps)[0] != '{' {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: capabilities must be a JSON object"}}, false
	}

	rawClient, okClient := fields["clientInfo"]
	if !okClient || len(bytes.TrimSpace(rawClient)) == 0 || bytes.TrimSpace(rawClient)[0] != '{' {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: clientInfo must be a JSON object"}}, false
	}
	clientFields, err := parseObjectNoDuplicateKeys(bytes.TrimSpace(rawClient))
	if err != nil {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: clientInfo: " + err.Error()}}, false
	}
	var clientName string
	if rn, ok := clientFields["name"]; !ok || json.Unmarshal(rn, &clientName) != nil || strings.TrimSpace(clientName) == "" {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid initialize params: clientInfo.name must be a non-empty string"}}, false
	}

	proto := defaultProtocolVersion
	if supportedProtocolVersions[protoReq] {
		proto = protoReq
	}
	return rpcResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result: map[string]any{
			"protocolVersion": proto,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "portus-cli", "version": version},
		},
	}, true
}

func listTools() []toolDefinition {
	ro := toolAnnotations{
		ReadOnlyHint:    true,
		DestructiveHint: false,
		IdempotentHint:  true,
		OpenWorldHint:   true,
	}
	placeTypeEnum := []string{"puerto", "localidad", "playa", "harbor", "town", "beach"}
	return []toolDefinition{
		{
			Name:        "portus_search_places",
			Description: "Search Spain's Puertos del Estado coastal places catalog (ports, towns, and beaches) with accent-insensitive matching and optional type filtering.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"query": map[string]any{"type": "string", "description": "Optional place name search query (accent-insensitive)."},
					"type":  map[string]any{"type": "string", "enum": placeTypeEnum, "description": "Optional place type filter."},
					"limit": map[string]any{"type": "integer", "minimum": 0, "maximum": 1000, "description": "Maximum number of results (default 25, 0 for all)."},
				},
			},
			Annotations: ro,
		},
		{
			Name:        "portus_sea_state",
			Description: "Fetch current coastal sea-state conditions from Puertos del Estado SIMO (waves, wind, temperatures, sea level, currents, alerts). Note: SIMO wind direction and sea-level vertical reference are labeled explicitly and are not directly comparable to station gauge readings.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"place"},
				"properties": map[string]any{
					"place": map[string]any{"type": "string", "minLength": 1, "pattern": `\S`, "description": "Coastal place name or numeric Portus place ID."},
					"type":  map[string]any{"type": "string", "enum": placeTypeEnum, "description": "Optional type to disambiguate places sharing a name (e.g. Barcelona harbor vs town)."},
				},
			},
			Annotations: ro,
		},
		{
			Name:        "portus_daily_forecast",
			Description: "Fetch multi-day coastal forecast (max wave height, wind, alerts) and high/low tide schedule in UTC day buckets from Puertos del Estado SIMO.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"place"},
				"properties": map[string]any{
					"place": map[string]any{"type": "string", "minLength": 1, "pattern": `\S`, "description": "Coastal place name or numeric Portus place ID."},
					"type":  map[string]any{"type": "string", "enum": placeTypeEnum, "description": "Optional type to disambiguate place names."},
					"days":  map[string]any{"type": "integer", "minimum": 1, "maximum": 10, "description": "Number of forecast days (default 3)."},
				},
			},
			Annotations: ro,
		},
		{
			Name:        "portus_hourly_waves",
			Description: "Fetch forward hourly wave height, period, direction, and wind forecast in UTC for the nearest Portus numerical wave grid point. Past/analysis hours are excluded by default unless include_past is true.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"place"},
				"properties": map[string]any{
					"place":        map[string]any{"type": "string", "minLength": 1, "pattern": `\S`, "description": "Coastal place name or numeric Portus place ID."},
					"type":         map[string]any{"type": "string", "enum": placeTypeEnum, "description": "Optional type to disambiguate place names."},
					"hours":        map[string]any{"type": "integer", "minimum": 1, "maximum": 168, "description": "Maximum number of hourly points to return (default 24)."},
					"include_past": map[string]any{"type": "boolean", "description": "If true, include past hours and the initial analysis entry from the model run (default false)."},
				},
			},
			Annotations: ro,
		},
		{
			Name:        "portus_list_stations",
			Description: "List Puertos del Estado oceanographic buoys, tide gauges, weather stations, and radars from the historical station catalog by variable. Note: active_only reflects upstream catalog flags (estado==0 && disponible), not live polling freshness.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties": map[string]any{
					"variable":    map[string]any{"type": "string", "enum": portus.ValidVariables, "description": "Measured variable (default WAVE)."},
					"active_only": map[string]any{"type": "boolean", "description": "Only include catalog stations with estado==0 and disponible==true."},
					"search":      map[string]any{"type": "string", "description": "Optional accent-insensitive station name or network filter."},
					"limit":       map[string]any{"type": "integer", "minimum": 0, "maximum": 1000, "description": "Maximum number of stations to return (default 50, 0 for all)."},
				},
			},
			Annotations: ro,
		},
		{
			Name:        "portus_station_observation",
			Description: "Fetch the latest scaled sensor readings (separating station coordinates and dropping faulty, null, or invalidly scaled parameters) from one Puertos del Estado oceanographic station ID.",
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"station_id"},
				"properties": map[string]any{
					"station_id": map[string]any{"type": "integer", "minimum": 1, "maximum": maxStationID, "description": "Numeric Puertos del Estado station ID (e.g. 1103)."},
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

// parseStrictArgs validates exact case-sensitive keys, rejects duplicate keys,
// rejects non-object arguments, and rejects explicit null property values (M11).
func parseStrictArgs(raw json.RawMessage, allowed map[string]bool) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return map[string]json.RawMessage{}, nil
	}
	if trimmed[0] != '{' {
		return nil, errors.New("arguments must be a JSON object")
	}
	fields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return nil, err
	}
	for k, v := range fields {
		if !allowed[k] {
			return nil, fmt.Errorf("unknown argument %q", k)
		}
		if bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return nil, fmt.Errorf("argument %q must not be null", k)
		}
	}
	return fields, nil
}

func decodeString(raw json.RawMessage, name string) (string, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fmt.Errorf("argument %q must be a string", name)
	}
	return s, nil
}

func decodeBool(raw json.RawMessage, name string) (bool, error) {
	var b bool
	if err := json.Unmarshal(raw, &b); err != nil {
		return false, fmt.Errorf("argument %q must be a boolean", name)
	}
	return b, nil
}

// decodeIntegral accepts JSON Schema integers (including exact integral numbers like 1.0)
// within [minVal, maxVal], rejecting fractional numbers, booleans, strings, and overflows (M11).
func decodeIntegral(raw json.RawMessage, name string, minVal, maxVal int) (int, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] == '"' || trimmed[0] == '{' || trimmed[0] == '[' || trimmed[0] == 't' || trimmed[0] == 'f' {
		return 0, fmt.Errorf("argument %q must be an integer", name)
	}
	if !bytes.ContainsAny(trimmed, ".eE") {
		n, err := strconv.ParseInt(string(trimmed), 10, 64)
		if err != nil || n < int64(minVal) || n > int64(maxVal) {
			return 0, fmt.Errorf("argument %q must be an integer between %d and %d", name, minVal, maxVal)
		}
		return int(n), nil
	}
	var f float64
	if err := json.Unmarshal(trimmed, &f); err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
		return 0, fmt.Errorf("argument %q must be an integer", name)
	}
	if f < float64(minVal) || f > float64(maxVal) {
		return 0, fmt.Errorf("argument %q must be an integer between %d and %d", name, minVal, maxVal)
	}
	return int(f), nil
}

func decodeStrictPlaceType(fields map[string]json.RawMessage) (string, error) {
	raw, ok := fields["type"]
	if !ok {
		return "", nil
	}
	s, err := decodeString(raw, "type")
	if err != nil {
		return "", err
	}
	if !mcpAllowedPlaceTypes[s] {
		return "", fmt.Errorf("argument %q must be one of puerto, localidad, playa, harbor, town, beach", "type")
	}
	return s, nil
}

func decodeRequiredPlace(fields map[string]json.RawMessage) (string, error) {
	raw, ok := fields["place"]
	if !ok {
		return "", errors.New("place is required")
	}
	s, err := decodeString(raw, "place")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(s) == "" {
		return "", errors.New("place must not be blank")
	}
	return s, nil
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
				"code":          "ambiguous_place",
				"message":       ambErr.Error(),
				"total_matches": ambErr.TotalMatches,
				"candidates":    ambErr.Candidates,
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
	trimmed := bytes.TrimSpace(rawParams)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: expected JSON object"}}
	}
	topFields, err := parseObjectNoDuplicateKeys(trimmed)
	if err != nil {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: " + err.Error()}}
	}
	for k := range topFields {
		if k != "name" && k != "arguments" && k != "_meta" {
			return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: fmt.Sprintf("invalid tools/call params: unknown field %q", k)}}
		}
	}
	rawName, okName := topFields["name"]
	var toolName string
	if !okName || json.Unmarshal(rawName, &toolName) != nil || strings.TrimSpace(toolName) == "" {
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: "invalid tools/call params: name must be a non-empty string"}}
	}
	rawArgs := topFields["arguments"]

	switch toolName {
	case "portus_search_places":
		fields, err := parseStrictArgs(rawArgs, map[string]bool{"query": true, "type": true, "limit": true})
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		var query string
		if r, ok := fields["query"]; ok {
			query, err = decodeString(r, "query")
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
		}
		placeType, err := decodeStrictPlaceType(fields)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		limit := 25
		if r, ok := fields["limit"]; ok {
			limit, err = decodeIntegral(r, "limit", 0, 1000)
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
		}
		places, err := client.SearchPlaces(ctx, query, placeType, limit)
		if err != nil {
			return mapDomainError(id, err)
		}
		return toolJSONResponse(id, map[string]any{"count": len(places), "places": places}, false)

	case "portus_sea_state":
		fields, err := parseStrictArgs(rawArgs, map[string]bool{"place": true, "type": true})
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		placeQuery, err := decodeRequiredPlace(fields)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		placeType, err := decodeStrictPlaceType(fields)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		place, err := client.ResolvePlace(ctx, placeQuery, placeType)
		if err != nil {
			return mapDomainError(id, err)
		}
		state, err := client.SeaState(ctx, place)
		if err != nil {
			return mapDomainError(id, err)
		}
		return toolJSONResponse(id, state, false)

	case "portus_daily_forecast":
		fields, err := parseStrictArgs(rawArgs, map[string]bool{"place": true, "type": true, "days": true})
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		placeQuery, err := decodeRequiredPlace(fields)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		placeType, err := decodeStrictPlaceType(fields)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		days := 3
		if r, ok := fields["days"]; ok {
			days, err = decodeIntegral(r, "days", 1, 10)
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
		}
		place, err := client.ResolvePlace(ctx, placeQuery, placeType)
		if err != nil {
			return mapDomainError(id, err)
		}
		forecast, err := client.DailyForecast(ctx, place, days)
		if err != nil {
			return mapDomainError(id, err)
		}
		return toolJSONResponse(id, forecast, false)

	case "portus_hourly_waves":
		fields, err := parseStrictArgs(rawArgs, map[string]bool{"place": true, "type": true, "hours": true, "include_past": true})
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		placeQuery, err := decodeRequiredPlace(fields)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		placeType, err := decodeStrictPlaceType(fields)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		hours := 24
		if r, ok := fields["hours"]; ok {
			hours, err = decodeIntegral(r, "hours", 1, 168)
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
		}
		includePast := false
		if r, ok := fields["include_past"]; ok {
			includePast, err = decodeBool(r, "include_past")
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
		}
		place, err := client.ResolvePlace(ctx, placeQuery, placeType)
		if err != nil {
			return mapDomainError(id, err)
		}
		hourly, err := client.HourlyWavesWithOptions(ctx, place, hours, includePast)
		if err != nil {
			return mapDomainError(id, err)
		}
		return toolJSONResponse(id, hourly, false)

	case "portus_list_stations":
		fields, err := parseStrictArgs(rawArgs, map[string]bool{"variable": true, "active_only": true, "search": true, "limit": true})
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		variable := "WAVE"
		if r, ok := fields["variable"]; ok {
			variable, err = decodeString(r, "variable")
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
			if !mcpAllowedVariables[variable] {
				return invalidParamsError(id, fmt.Sprintf("variable must be one of %s", strings.Join(portus.ValidVariables, ", ")))
			}
		}
		activeOnly := false
		if r, ok := fields["active_only"]; ok {
			activeOnly, err = decodeBool(r, "active_only")
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
		}
		var search string
		if r, ok := fields["search"]; ok {
			search, err = decodeString(r, "search")
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
		}
		limit := 50
		if r, ok := fields["limit"]; ok {
			limit, err = decodeIntegral(r, "limit", 0, 1000)
			if err != nil {
				return invalidParamsError(id, err.Error())
			}
		}
		stations, err := client.Stations(ctx, variable, activeOnly)
		if err != nil {
			return mapDomainError(id, err)
		}
		if q := portus.FoldText(search); q != "" {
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
		return toolJSONResponse(id, map[string]any{"variable": variable, "count": len(stations), "stations": stations}, false)

	case "portus_station_observation":
		fields, err := parseStrictArgs(rawArgs, map[string]bool{"station_id": true, "variables": true})
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		rawID, okID := fields["station_id"]
		if !okID {
			return invalidParamsError(id, "station_id is required")
		}
		stationID, err := decodeIntegral(rawID, "station_id", 1, maxStationID)
		if err != nil {
			return invalidParamsError(id, err.Error())
		}
		var vars []string
		if rawVars, ok := fields["variables"]; ok {
			var rawElems []json.RawMessage
			if err := json.Unmarshal(rawVars, &rawElems); err != nil {
				return invalidParamsError(id, "variables must be an array of strings")
			}
			vars = make([]string, 0, len(rawElems))
			for i, elem := range rawElems {
				if bytes.Equal(bytes.TrimSpace(elem), []byte("null")) {
					return invalidParamsError(id, fmt.Sprintf("variables[%d] must not be null", i))
				}
				var v string
				if err := json.Unmarshal(elem, &v); err != nil {
					return invalidParamsError(id, fmt.Sprintf("variables[%d] must be a string", i))
				}
				if !mcpAllowedVariables[v] {
					return invalidParamsError(id, fmt.Sprintf("variables[%d] must be one of %s", i, strings.Join(portus.ValidVariables, ", ")))
				}
				vars = append(vars, v)
			}
		}
		obs, err := client.StationObservation(ctx, stationID, vars)
		if err != nil {
			return mapDomainError(id, err)
		}
		return toolJSONResponse(id, obs, false)

	default:
		return rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: -32602, Message: fmt.Sprintf("unknown tool: %s", toolName)}}
	}
}
