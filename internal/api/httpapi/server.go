package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"

	"tlsrequester/internal/engine"
	"tlsrequester/pkg/requester"
)

type Server struct {
	engine    *engine.Engine
	authToken string
	mux       *http.ServeMux
	tasksMu   sync.Mutex
	tasks     map[string]*streamTask
}

type streamTask struct {
	cancel context.CancelFunc
	first  *requester.StreamFrame
	frames <-chan requester.StreamFrame
}

func New(engine *engine.Engine, authToken string) *Server {
	s := &Server{
		engine:    engine,
		authToken: authToken,
		mux:       http.NewServeMux(),
		tasks:     make(map[string]*streamTask),
	}
	s.routes()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.authToken != "" && !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, requester.ErrorResponse{Error: requester.Error{
			Code:    "unauthorized",
			Message: "unauthorized",
			Phase:   "auth",
		}})
		return
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) routes() {
	s.mux.HandleFunc("/healthz", s.handleHealth)
	s.mux.HandleFunc("/v1/request", s.handleRequest)
	s.mux.HandleFunc("/v1/request/start", s.handleStart)
	s.mux.HandleFunc("/v1/response/", s.handleResponse)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w)
		return
	}
	var req requester.Request
	if err := decodeJSON(r, &req); err != nil {
		writeRequesterError(w, http.StatusBadRequest, requester.Error{
			Code:    "invalid_request",
			Message: "invalid JSON request",
			Detail:  err.Error(),
			Phase:   "request",
		})
		return
	}
	if req.Stream {
		s.writeStream(w, r.Context(), s.engine.Stream(r.Context(), req), nil)
		return
	}
	resp, err := s.engine.Do(r.Context(), req)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w)
		return
	}
	var req requester.Request
	if err := decodeJSON(r, &req); err != nil {
		writeRequesterError(w, http.StatusBadRequest, requester.Error{
			Code:    "invalid_request",
			Message: "invalid JSON request",
			Detail:  err.Error(),
			Phase:   "request",
		})
		return
	}
	req.Stream = true
	ctx, cancel := context.WithCancel(context.Background())
	frames := s.engine.Stream(ctx, req)
	first, ok := <-frames
	if !ok {
		cancel()
		writeRequesterError(w, http.StatusBadGateway, requester.Error{
			Code:    "internal_error",
			Message: "stream ended before headers",
			Phase:   "response_header",
		})
		return
	}
	id := first.RequestID
	if id == "" {
		id = req.RequestID
	}
	if first.Type == "error" {
		cancel()
		writeJSON(w, http.StatusOK, map[string]any{
			"request_id":   id,
			"status_ready": false,
			"error":        first.Error,
		})
		return
	}
	task := &streamTask{
		cancel: cancel,
		first:  &first,
		frames: frames,
	}
	s.tasksMu.Lock()
	s.tasks[id] = task
	s.tasksMu.Unlock()
	resp := map[string]any{
		"request_id":   id,
		"status_ready": first.Type == "headers",
	}
	if first.Type == "headers" {
		resp["status"] = first.Status
		resp["headers"] = first.Headers
		resp["tls"] = first.TLS
	} else if first.Type == "error" {
		resp["error"] = first.Error
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleResponse(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/v1/response/")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) != 2 || parts[1] != "stream" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w)
		return
	}
	id := parts[0]
	s.tasksMu.Lock()
	task := s.tasks[id]
	delete(s.tasks, id)
	s.tasksMu.Unlock()
	if task == nil {
		writeRequesterError(w, http.StatusNotFound, requester.Error{
			Code:      "invalid_request",
			Message:   "unknown request_id",
			Phase:     "request",
			RequestID: id,
		})
		return
	}
	defer task.cancel()
	s.writeStream(w, r.Context(), task.frames, task.first)
}

func (s *Server) writeStream(w http.ResponseWriter, ctx context.Context, frames <-chan requester.StreamFrame, first *requester.StreamFrame) {
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	flusher, _ := w.(http.Flusher)
	writeFrame := func(frame requester.StreamFrame) bool {
		if err := enc.Encode(frame); err != nil {
			return false
		}
		if flusher != nil {
			flusher.Flush()
		}
		return true
	}
	if first != nil {
		if !writeFrame(*first) {
			return
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case frame, ok := <-frames:
			if !ok {
				return
			}
			if !writeFrame(frame) {
				return
			}
		}
	}
}

func (s *Server) authorized(r *http.Request) bool {
	if r.Header.Get("X-TLS-Requester-Token") == s.authToken {
		return true
	}
	auth := r.Header.Get("Authorization")
	return auth == "Bearer "+s.authToken
}

func decodeJSON(r *http.Request, dst any) error {
	defer r.Body.Close()
	decoder := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64<<20))
	decoder.DisallowUnknownFields()
	return decoder.Decode(dst)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeMethodNotAllowed(w http.ResponseWriter) {
	writeRequesterError(w, http.StatusMethodNotAllowed, requester.Error{
		Code:    "invalid_request",
		Message: "method not allowed",
		Phase:   "request",
	})
}

func writeEngineError(w http.ResponseWriter, err error) {
	var coded *requester.CodedError
	if errors.As(err, &coded) {
		writeRequesterError(w, statusForCode(coded.Code), requester.Error{
			Code:      coded.Code,
			Message:   coded.Message,
			Detail:    err.Error(),
			Retryable: coded.Retryable,
			Phase:     coded.Phase,
		})
		return
	}
	writeRequesterError(w, http.StatusInternalServerError, requester.Error{
		Code:    "internal_error",
		Message: "internal error",
		Detail:  err.Error(),
		Phase:   "internal",
	})
}

func writeRequesterError(w http.ResponseWriter, status int, err requester.Error) {
	writeJSON(w, status, requester.ErrorResponse{Error: err})
}

func statusForCode(code string) int {
	switch code {
	case "invalid_request":
		return http.StatusBadRequest
	case "canceled":
		return http.StatusRequestTimeout
	case "timeout", "stream_idle_timeout":
		return http.StatusGatewayTimeout
	case "too_many_redirects":
		return http.StatusBadGateway
	default:
		return http.StatusBadGateway
	}
}
