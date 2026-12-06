// Package proxy implements the dual HTTP/1.1 reverse proxy for Cloud Code and
// AICode endpoints with transparent OAuth token swapping, SSE first-frame
// failover, and lossless failover ID remapping.
package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"time"

	"github.com/amryadam/agy-pool/internal/events"
	"github.com/amryadam/agy-pool/internal/oauth"
	"github.com/amryadam/agy-pool/internal/quota"
	"github.com/amryadam/agy-pool/internal/router"
)

const (
	// MaxBufferBytes is the maximum request body buffered in memory for replay.
	// Larger bodies stream directly to upstream without retry.
	MaxBufferBytes = 64 << 20 // 64 MiB

	// DefaultCloudCodeUpstream is the default Cloud Code API origin.
	DefaultCloudCodeUpstream = "https://daily-cloudcode-pa.googleapis.com"

	// DefaultAICodeUpstream is the default AICode API origin.
	DefaultAICodeUpstream = "https://aicode.googleapis.com"

	maxErrorBodyBytes = 1 << 20
	streamChunkSize   = 32 << 10
)

// Config configures the dual reverse proxy Server.
type Config struct {
	CloudCodeUpstream string // default DefaultCloudCodeUpstream
	AICodeUpstream    string // default DefaultAICodeUpstream
	Router            *router.Router
	Tokens            *oauth.TokenManager
	Quota             *quota.Client
	Events            *events.Log       // optional; nil disables event logging
	Transport         http.RoundTripper // optional; defaults to http.DefaultTransport
}

// Server exposes HTTP/1.1 reverse proxy handlers for Cloud Code and AICode
// traffic with reactive failover and token management.
//
//     agy request
//       -> buffer body (<= 64 MiB; oversized streams without retry)
//       -> router.Select(cascadeID, group)
//       -> attach Bearer token (preserving User-Agent)
//       -> upstream request
//            |-- 200 SSE (peek first data: line) -> stream & flush
//            |-- 429/RESOURCE_EXHAUSTED -> reset -> remap -> retry
//            |-- 401 -> force refresh -> retry once -> mark auth error
//            +-- 403 TOS_VIOLATION -> quarantine -> fail loud
//
// Guarantees:
// - Normal path forwards raw request bytes untouched (zero re-serialization).
// - Failover patches request.labels IDs losslessly via json.RawMessage.
// - Client cancellation aborts cleanly without marking cooldowns or failures.
type Server struct {
	cloudCodeURL *url.URL
	aiCodeURL    *url.URL
	router       *router.Router
	tokens       *oauth.TokenManager
	quota        *quota.Client
	events       *events.Log
	transport    http.RoundTripper
}

// New validates cfg and constructs a Server ready to serve Cloud Code and
// AICode traffic.
func New(cfg Config) (*Server, error) {
	if cfg.Router == nil {
		return nil, errors.New("proxy: Router must not be nil")
	}
	if cfg.Tokens == nil {
		return nil, errors.New("proxy: Tokens must not be nil")
	}

	cloudRaw := strings.TrimSpace(cfg.CloudCodeUpstream)
	if cloudRaw == "" {
		cloudRaw = DefaultCloudCodeUpstream
	}
	cloudURL, err := parseUpstreamURL(cloudRaw)
	if err != nil {
		return nil, fmt.Errorf("proxy: invalid CloudCodeUpstream: %w", err)
	}

	aiRaw := strings.TrimSpace(cfg.AICodeUpstream)
	if aiRaw == "" {
		aiRaw = DefaultAICodeUpstream
	}
	aiURL, err := parseUpstreamURL(aiRaw)
	if err != nil {
		return nil, fmt.Errorf("proxy: invalid AICodeUpstream: %w", err)
	}

	transport := cfg.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}

	qc := cfg.Quota
	if qc == nil {
		qc = quota.NewClient(cloudURL.String(), &http.Client{Transport: transport})
	}

	return &Server{
		cloudCodeURL: cloudURL,
		aiCodeURL:    aiURL,
		router:       cfg.Router,
		tokens:       cfg.Tokens,
		quota:        qc,
		events:       cfg.Events,
		transport:    transport,
	}, nil
}

// CloudCodeHandler returns the http.Handler forwarding traffic to CloudCodeUpstream.
func (s *Server) CloudCodeHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.serveProxy(w, r, s.cloudCodeURL)
	})
}

// AICodeHandler returns the http.Handler forwarding traffic to AICodeUpstream.
func (s *Server) AICodeHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.serveProxy(w, r, s.aiCodeURL)
	})
}

type bufferedRequest struct {
	rawBody    []byte
	streamBody io.Reader
	canRetry   bool
	isJSON     bool
	group      router.ModelGroup
	cascadeID  string
}

func (s *Server) serveProxy(w http.ResponseWriter, r *http.Request, upstream *url.URL) {
	if s.quota != nil {
		s.quota.ObserveUserAgent(r.Header.Get("User-Agent"))
	}

	// 1. Read up to MaxBufferBytes+1 to decide buffered replay vs streaming pass-through.
	reqData, err := readIncomingBody(r)
	if err != nil {
		if isClientCanceled(r.Context(), err) {
			return
		}
		http.Error(w, "failed to read request body", http.StatusBadGateway)
		return
	}

	// 2. Select initial account (falling back to earliest cooldown if all cooling).
	decision, ok := s.router.Select(reqData.cascadeID, reqData.group)
	if !ok {
		decision, ok = s.router.SelectEarliestCooldown(reqData.cascadeID, reqData.group)
		if !ok {
			http.Error(w, "no eligible accounts available", http.StatusServiceUnavailable)
			return
		}
	}

	// 3. Execute upstream attempts with reactive 401 refresh and 429/SSE failover.
	tried := map[string]bool{decision.Alias: true}
	retried401 := false
	forcedToken := ""

	for {
		if r.Context().Err() != nil {
			return
		}

		token := forcedToken
		forcedToken = ""
		if token == "" {
			token, err = s.tokens.AccessToken(r.Context(), decision.Alias)
			if err != nil {
				if isClientCanceled(r.Context(), err) {
					return
				}
				if s.tokens.HasAuthError(decision.Alias) {
					s.router.MarkAuthError(decision.Alias, true)
					if reqData.canRetry {
						if next, ok := s.selectNextUntried(reqData.cascadeID, reqData.group, tried); ok {
							decision = next
							tried[decision.Alias] = true
							retried401 = false
							continue
						}
					}
				}
				http.Error(w, "failed to obtain upstream access token", http.StatusBadGateway)
				return
			}
		}

		outReq, err := buildUpstreamRequest(r, upstream, reqData, decision.Remap, token)
		if err != nil {
			http.Error(w, "failed to build upstream request", http.StatusBadGateway)
			return
		}

		resp, err := s.transport.RoundTrip(outReq)
		if err != nil {
			if isClientCanceled(r.Context(), err) {
				return
			}
			http.Error(w, "upstream request failed", http.StatusBadGateway)
			return
		}

		// 4. Dispatch response by status code and SSE framing rules.
		switch resp.StatusCode {
		case http.StatusUnauthorized:
			action, nextToken := s.handle401(w, r, resp, decision.Alias, reqData.canRetry && !retried401)
			if action == outcomeRetry401 {
				retried401 = true
				forcedToken = nextToken
				continue
			}
			return

		case http.StatusForbidden:
			s.handle403(w, r, resp, decision.Alias)
			return

		case http.StatusTooManyRequests:
			nextDecision, retry := s.handle429(w, r, resp, decision, token, reqData, tried)
			if retry {
				decision = nextDecision
				tried[decision.Alias] = true
				retried401 = false
				continue
			}
			return

		case http.StatusOK:
			if isEventStream(resp.Header) {
				nextDecision, retry := s.handleSSE(w, r, resp, decision, token, reqData, tried)
				if retry {
					decision = nextDecision
					tried[decision.Alias] = true
					retried401 = false
					continue
				}
				return
			}
			writePassthroughResponse(w, resp)
			return

		default:
			writePassthroughResponse(w, resp)
			return
		}
	}
}

type authOutcome int

const (
	outcomeDone authOutcome = iota
	outcomeRetry401
)

func (s *Server) handle401(
	w http.ResponseWriter,
	r *http.Request,
	resp *http.Response,
	alias string,
	allowRefreshRetry bool,
) (authOutcome, string) {
	if allowRefreshRetry {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		_ = resp.Body.Close()

		newTok, err := s.tokens.ForceRefresh(r.Context(), alias)
		if err != nil {
			if isClientCanceled(r.Context(), err) {
				return outcomeDone, ""
			}
			s.router.MarkAuthError(alias, true)
			http.Error(w, "upstream authentication failed", http.StatusUnauthorized)
			return outcomeDone, ""
		}
		return outcomeRetry401, newTok
	}

	s.router.MarkAuthError(alias, true)
	writePassthroughResponse(w, resp)
	return outcomeDone, ""
}

func (s *Server) handle403(w http.ResponseWriter, r *http.Request, resp *http.Response, alias string) {
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	if err != nil && isClientCanceled(r.Context(), err) {
		return
	}
	if bytes.Contains(body, []byte("TOS_VIOLATION")) {
		s.router.MarkSuspended(alias)
		s.recordEvent(events.Event{
			Type:   "suspended",
			Alias:  alias,
			Reason: "403_TOS_VIOLATION",
		})
	}
	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

func (s *Server) handle429(
	w http.ResponseWriter,
	r *http.Request,
	resp *http.Response,
	decision router.RouteDecision,
	token string,
	reqData bufferedRequest,
	tried map[string]bool,
) (router.RouteDecision, bool) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	_ = resp.Body.Close()
	if err != nil && isClientCanceled(r.Context(), err) {
		return router.RouteDecision{}, false
	}

	resetTime := s.quota.LookupResetTime(r.Context(), decision.Alias, token, r.Header.Get("User-Agent"), reqData.group)

	if reqData.canRetry {
		next, ok := s.router.Failover(reqData.cascadeID, decision.Alias, reqData.group, resetTime)
		if ok && !tried[next.Alias] {
			s.recordEvent(events.Event{
				Type:      "failover",
				From:      decision.Alias,
				To:        next.Alias,
				Group:     string(reqData.group),
				Reason:    "429",
				ResetTime: resetTime.UTC().Format(time.RFC3339),
				PinsMoved: 1,
			})
			return next, true
		}
	} else {
		s.router.MarkCooldown(decision.Alias, reqData.group, resetTime)
	}

	s.recordEvent(events.Event{
		Type:      "cooldown",
		Alias:     decision.Alias,
		Group:     string(reqData.group),
		Reason:    "429",
		ResetTime: resetTime.UTC().Format(time.RFC3339),
	})

	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
	return router.RouteDecision{}, false
}

// handleSSE peeks lines until the first non-comment SSE data line before
// writing response headers. If that line contains RESOURCE_EXHAUSTED, it fails
// over cleanly; once a healthy data line arrives, headers are committed and
// all remaining chunks flush directly to the client with no further retries.
func (s *Server) handleSSE(
	w http.ResponseWriter,
	r *http.Request,
	resp *http.Response,
	decision router.RouteDecision,
	token string,
	reqData bufferedRequest,
	tried map[string]bool,
) (router.RouteDecision, bool) {
	defer resp.Body.Close()

	br := bufio.NewReader(resp.Body)
	var prefix bytes.Buffer

	// 1. Buffer leading blank/comment lines until the first data: line.
	for {
		line, readErr := br.ReadBytes('\n')
		if len(line) > 0 {
			prefix.Write(line)
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 && !bytes.HasPrefix(trimmed, []byte(":")) && bytes.HasPrefix(trimmed, []byte("data:")) {
				if bytes.Contains(line, []byte("RESOURCE_EXHAUSTED")) {
					resetTime := s.quota.LookupResetTime(
						r.Context(),
						decision.Alias,
						token,
						r.Header.Get("User-Agent"),
						reqData.group,
					)
					if reqData.canRetry {
						next, ok := s.router.Failover(reqData.cascadeID, decision.Alias, reqData.group, resetTime)
						if ok && !tried[next.Alias] {
							s.recordEvent(events.Event{
								Type:      "failover",
								From:      decision.Alias,
								To:        next.Alias,
								Group:     string(reqData.group),
								Reason:    "RESOURCE_EXHAUSTED",
								ResetTime: resetTime.UTC().Format(time.RFC3339),
								PinsMoved: 1,
							})
							return next, true
						}
					} else {
						s.router.MarkCooldown(decision.Alias, reqData.group, resetTime)
					}
					s.recordEvent(events.Event{
						Type:      "cooldown",
						Alias:     decision.Alias,
						Group:     string(reqData.group),
						Reason:    "RESOURCE_EXHAUSTED",
						ResetTime: resetTime.UTC().Format(time.RFC3339),
					})
				}
				break
			}
		}
		if readErr != nil {
			if isClientCanceled(r.Context(), readErr) {
				return router.RouteDecision{}, false
			}
			break
		}
	}

	// 2. Commit 200 OK headers, write peeked prefix, and flush remaining chunks.
	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)

	flusher, _ := w.(http.Flusher)
	if prefix.Len() > 0 {
		if _, err := w.Write(prefix.Bytes()); err != nil {
			return router.RouteDecision{}, false
		}
		if flusher != nil {
			flusher.Flush()
		}
	}

	buf := make([]byte, streamChunkSize)
	for {
		n, err := br.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return router.RouteDecision{}, false
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			return router.RouteDecision{}, false
		}
	}
}

func (s *Server) recordEvent(ev events.Event) {
	if s.events != nil {
		s.events.Record(ev)
	}
}

func (s *Server) selectNextUntried(cascadeID string, group router.ModelGroup, tried map[string]bool) (router.RouteDecision, bool) {
	next, ok := s.router.Select(cascadeID, group)
	if !ok || tried[next.Alias] {
		return router.RouteDecision{}, false
	}
	return next, true
}

type requestMeta struct {
	Model   string `json:"model"`
	Request struct {
		Labels struct {
			CascadeID string `json:"cascade_id"`
		} `json:"labels"`
	} `json:"request"`
}

func readIncomingBody(r *http.Request) (bufferedRequest, error) {
	res := bufferedRequest{
		canRetry: true,
		isJSON:   isJSONContentType(r.Header.Get("Content-Type")),
		group:    router.GroupGemini,
	}
	if r.Body == nil {
		return res, nil
	}

	buf, err := io.ReadAll(io.LimitReader(r.Body, MaxBufferBytes+1))
	if err != nil {
		return bufferedRequest{}, err
	}

	if len(buf) > MaxBufferBytes {
		res.canRetry = false
		res.streamBody = io.MultiReader(bytes.NewReader(buf), r.Body)
		return res, nil
	}

	_ = r.Body.Close()
	res.rawBody = buf

	if res.isJSON && len(buf) > 0 {
		var meta requestMeta
		if err := json.Unmarshal(buf, &meta); err == nil {
			res.group = router.ClassifyModel(meta.Model)
			res.cascadeID = meta.Request.Labels.CascadeID
		}
	}
	return res, nil
}

func buildUpstreamRequest(
	in *http.Request,
	upstream *url.URL,
	reqData bufferedRequest,
	remap *router.RemappedIDs,
	accessToken string,
) (*http.Request, error) {
	targetURL := *upstream
	targetURL.Path = joinURLPath(upstream.Path, in.URL.Path)
	targetURL.RawPath = ""
	targetURL.RawQuery = in.URL.RawQuery

	var body io.Reader
	var contentLength int64

	if reqData.canRetry {
		payload := reqData.rawBody
		if remap != nil && reqData.isJSON && len(payload) > 0 {
			if patched, err := patchRemappedIDs(payload, remap); err == nil {
				payload = patched
			}
		}
		if len(payload) > 0 {
			body = bytes.NewReader(payload)
			contentLength = int64(len(payload))
		}
	} else {
		body = reqData.streamBody
		contentLength = in.ContentLength
	}

	outReq, err := http.NewRequestWithContext(in.Context(), in.Method, targetURL.String(), body)
	if err != nil {
		return nil, err
	}
	outReq.Host = upstream.Host
	outReq.Header = in.Header.Clone()
	stripHopByHopHeaders(outReq.Header)
	outReq.Header.Set("Authorization", "Bearer "+accessToken)

	if remap != nil && outReq.Header.Get("X-Aicode-Trajectory-Id") != "" {
		outReq.Header.Set("X-Aicode-Trajectory-Id", remap.TrajectoryID)
	}

	if reqData.canRetry {
		outReq.ContentLength = contentLength
		outReq.Header.Del("Content-Length")
	} else {
		outReq.ContentLength = contentLength
	}
	return outReq, nil
}

// patchRemappedIDs replaces request.labels.{cascade_id, trajectory_id, sessionId}
// while keeping all other JSON fields (such as systemInstruction, tools, and
// contents) as untouched json.RawMessage bytes.
//
// Examples: {"request":{"labels":{"cascade_id":"old"},"contents":[...]}}
// -> {"request":{"labels":{"cascade_id":"<new>","trajectory_id":"<new>","sessionId":"<new>"},"contents":[...]}}.
func patchRemappedIDs(raw []byte, remap *router.RemappedIDs) ([]byte, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, err
	}
	reqRaw, ok := root["request"]
	if !ok {
		return raw, nil
	}

	var reqObj map[string]json.RawMessage
	if err := json.Unmarshal(reqRaw, &reqObj); err != nil {
		return nil, err
	}
	labelsRaw, ok := reqObj["labels"]
	if !ok {
		return raw, nil
	}

	var labels map[string]json.RawMessage
	if err := json.Unmarshal(labelsRaw, &labels); err != nil {
		return nil, err
	}
	if labels == nil {
		return raw, nil
	}

	setRawString := func(m map[string]json.RawMessage, k, v string) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		m[k] = b
		return nil
	}

	if err := setRawString(labels, "cascade_id", remap.CascadeID); err != nil {
		return nil, err
	}
	if err := setRawString(labels, "trajectory_id", remap.TrajectoryID); err != nil {
		return nil, err
	}
	if err := setRawString(labels, "sessionId", remap.SessionID); err != nil {
		return nil, err
	}

	patchedLabels, err := json.Marshal(labels)
	if err != nil {
		return nil, err
	}
	reqObj["labels"] = patchedLabels

	patchedReq, err := json.Marshal(reqObj)
	if err != nil {
		return nil, err
	}
	root["request"] = patchedReq

	return json.Marshal(root)
}

func writePassthroughResponse(w http.ResponseWriter, resp *http.Response) {
	defer resp.Body.Close()
	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func copyResponseHeaders(dst, src http.Header) {
	cleaned := src.Clone()
	stripHopByHopHeaders(cleaned)
	for k, vals := range cleaned {
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

var hopByHopHeaders = []string{
	"Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

func stripHopByHopHeaders(h http.Header) {
	for _, connVal := range h.Values("Connection") {
		for _, field := range strings.Split(connVal, ",") {
			if name := textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(field)); name != "" {
				h.Del(name)
			}
		}
	}
	for _, k := range hopByHopHeaders {
		h.Del(k)
	}
}

func isJSONContentType(ct string) bool {
	if ct == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return strings.Contains(strings.ToLower(ct), "application/json")
	}
	return strings.EqualFold(mediaType, "application/json")
}

func isEventStream(h http.Header) bool {
	ct := h.Get("Content-Type")
	if ct == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return strings.Contains(strings.ToLower(ct), "text/event-stream")
	}
	return strings.EqualFold(mediaType, "text/event-stream")
}

func isClientCanceled(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, context.Canceled)
}

func parseUpstreamURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("missing scheme or host in %q", raw)
	}
	return u, nil
}

func joinURLPath(basePath, reqPath string) string {
	if basePath == "" || basePath == "/" {
		return reqPath
	}
	return strings.TrimRight(basePath, "/") + "/" + strings.TrimLeft(reqPath, "/")
}
