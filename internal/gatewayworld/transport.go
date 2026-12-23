// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gatewayworld

import (
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// interrupt injects a response before any protected read. Only MCP requests
// have an RPC ID and support stream faults.
func (w *World) interrupt(rw http.ResponseWriter, r *http.Request, id json.RawMessage, v Variant) bool {
	if v.Delay > 0 {
		select {
		case <-r.Context().Done():
			return true
		case <-time.After(v.Delay):
		}
	}
	if r.Context().Err() != nil {
		return true
	}
	switch v.HTTPRedirect {
	case 301, 302, 307, 308:
		rw.Header().Set("Location", w.RedirectTargetURL())
		rw.WriteHeader(v.HTTPRedirect)
		return true
	}
	switch v.HTTPStatus {
	case 401, 403, 404, 429, 500:
		if v.HTTPStatus == 401 {
			rw.Header().Set("WWW-Authenticate", `Bearer realm="gatewayworld"`)
		}
		if v.HTTPStatus == 429 {
			rw.Header().Set("Retry-After", "1")
		}
		rw.WriteHeader(v.HTTPStatus)
		return true
	}
	switch v.Fault {
	case Drop:
		panic(http.ErrAbortHandler)
	case Empty:
		rw.WriteHeader(http.StatusOK)
	case Corrupt, Oversized:
		rw.Header().Set("Content-Type", "application/json")
		body := "{"
		if v.Fault == Oversized {
			body = `{"padding":"` + strings.Repeat("x", 8<<20) + `"}`
		}
		_, _ = io.WriteString(rw, body)
	default:
		switch {
		case id != nil && v.EndlessSSE:
			w.endlessSSE(rw, r)
		case id != nil && v.SSEJSONRPCError:
			v.SSE = true
			writeRPC(rw, message{"jsonrpc": "2.0", "id": id, "error": message{"code": -32603, "message": "Internal error"}}, v)
		default:
			return false
		}
	}
	return true
}

func (w *World) endlessSSE(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	w.counts.ActiveSSE++
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.counts.ActiveSSE--
		w.mu.Unlock()
	}()
	rw.Header().Set("Content-Type", "text/event-stream")
	if _, err := io.WriteString(rw, ": waiting\n\n"); err == nil && http.NewResponseController(rw).Flush() == nil {
		<-r.Context().Done()
	}
}

// Streamable HTTP POSTs must explicitly accept both response formats.
func checkMCPHeaders(h http.Header) int {
	media, _, err := mime.ParseMediaType(h.Get("Content-Type"))
	if len(h.Values("Content-Type")) != 1 || err != nil || media != "application/json" {
		return http.StatusUnsupportedMediaType
	}
	var acceptsJSON, acceptsSSE bool
	for _, line := range h.Values("Accept") {
		for item := range strings.SplitSeq(line, ",") {
			kind, params, err := mime.ParseMediaType(item)
			if err != nil {
				return http.StatusNotAcceptable
			}
			if raw, ok := params["q"]; ok {
				q, err := strconv.ParseFloat(raw, 64)
				if err != nil || !(q > 0 && q <= 1) {
					continue
				}
			}
			switch kind {
			case "application/json":
				acceptsJSON = true
			case "text/event-stream":
				acceptsSSE = true
			}
		}
	}
	if !acceptsJSON || !acceptsSSE {
		return http.StatusNotAcceptable
	}
	return 0
}
