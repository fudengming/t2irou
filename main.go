package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultPingTimeout    = 2 * time.Second
	defaultRequestTimeout = 30 * time.Second
	defaultBindingTTL     = time.Hour
	defaultCleanupEvery   = 5 * time.Minute
	maxCleanupScanPerTick = 2048
	maxCleanupBatchSize   = 512
)

type Config struct {
	Listen          string   `json:"listen"`
	Port            string   `json:"port"`
	Addresses       []string `json:"addresses"`
	PingTimeout     string   `json:"ping_timeout"`
	RequestTimeout  string   `json:"request_timeout"`
	BindingTTL      string   `json:"binding_ttl"`
	CleanupInterval string   `json:"cleanup_interval"`
}

type Server struct {
	addresses   []*url.URL
	pingTimeout time.Duration
	bindingTTL  time.Duration
	client      *http.Client

	mu       sync.RWMutex
	bindings map[string]bindingEntry
}

type bindingEntry struct {
	backend   *url.URL
	expiresAt time.Time
}

func main() {
	configPath := flag.String("config", "config.json", "config json path")
	listenFlag := flag.String("listen", "", "listen address, for example :8160")
	portFlag := flag.String("port", "", "listen port, for example 8160")
	flag.Parse()

	// Compatibility: go run . config.json 8160
	args := flag.Args()
	if len(args) >= 1 && *configPath == "config.json" {
		*configPath = args[0]
	}
	if len(args) >= 2 && *listenFlag == "" && *portFlag == "" {
		*portFlag = args[1]
	}

	cfg, err := loadConfig(*configPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	listen := firstNonEmpty(*listenFlag, listenFromPort(*portFlag), cfg.Listen, listenFromPort(cfg.Port), ":8160")
	pingTimeout := mustParseDuration("ping_timeout", cfg.PingTimeout, defaultPingTimeout)
	requestTimeout := mustParseDuration("request_timeout", cfg.RequestTimeout, defaultRequestTimeout)
	bindingTTL := mustParseDuration("binding_ttl", cfg.BindingTTL, defaultBindingTTL)
	cleanupEvery := mustParseDuration("cleanup_interval", cfg.CleanupInterval, defaultCleanupEvery)

	server, err := NewServer(cfg.Addresses, pingTimeout, requestTimeout, bindingTTL, cleanupEvery)
	if err != nil {
		log.Fatalf("init server: %v", err)
	}

	log.Printf(
		"listen on %s, backends: %s, request_timeout=%s, binding_ttl=%s",
		listen,
		joinURLs(server.addresses),
		requestTimeout,
		bindingTTL,
	)
	if err := http.ListenAndServe(listen, server); err != nil {
		log.Fatal(err)
	}
}

func loadConfig(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}

	// Supports the simple array format used by the current config.json:
	// ["192.168.25.11:8999", "192.168.25.3:8999"]
	var list []string
	if err := json.Unmarshal(b, &list); err == nil {
		return Config{Addresses: list}, nil
	}

	// Also supports object format:
	// {
	//   "listen": ":8160",
	//   "addresses": ["http://127.0.0.1:8999"],
	//   "ping_timeout": "2s",
	//   "request_timeout": "30s",
	//   "binding_ttl": "1h",
	//   "cleanup_interval": "5m"
	// }
	var cfg Config
	if err := json.Unmarshal(b, &cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func mustParseDuration(name, value string, fallback time.Duration) time.Duration {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	parsed, err := time.ParseDuration(value)
	if err != nil {
		log.Fatalf("invalid %s %q: %v", name, value, err)
	}
	if parsed <= 0 {
		log.Fatalf("invalid %s %q: duration must be positive", name, value)
	}
	return parsed
}

func NewServer(rawAddresses []string, pingTimeout, requestTimeout, bindingTTL, cleanupEvery time.Duration) (*Server, error) {
	if len(rawAddresses) == 0 {
		return nil, errors.New("config contains no addresses")
	}

	addresses := make([]*url.URL, 0, len(rawAddresses))
	for _, raw := range rawAddresses {
		u, err := parseBackendURL(raw)
		if err != nil {
			return nil, fmt.Errorf("invalid address %q: %w", raw, err)
		}
		addresses = append(addresses, u)
	}

	server := &Server{
		addresses:   addresses,
		pingTimeout: pingTimeout,
		bindingTTL:  bindingTTL,
		client:      &http.Client{Timeout: requestTimeout},
		bindings:    make(map[string]bindingEntry),
	}
	go server.cleanupExpiredBindings(cleanupEvery)
	return server, nil
}

func parseBackendURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("empty address")
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return nil, errors.New("missing host")
	}
	return u, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/text2img/generate":
		s.handleGenerate(w, r)
	case r.Method == http.MethodGet && isDataPath(r.URL.Path):
		s.handleData(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleGenerate(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	backend, ok := s.firstReachableBackend(r.Context())
	if !ok {
		http.Error(w, "no reachable backend", http.StatusInternalServerError)
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read request body failed", http.StatusInternalServerError)
		return
	}

	target := buildTargetURL(backend, r.URL)
	if !requestWantsJSON(body) {
		redirect307(w, target)
		return
	}

	respBody, status, header, err := s.forwardRequest(r, target, body)
	if err != nil {
		http.Error(w, "forward request failed: "+err.Error(), http.StatusInternalServerError)
		return
	}

	if id, ok := normalizedResponseID(respBody); ok {
		s.bind(id, backend)
		log.Printf("bind id %s -> %s", id, backend.String())
	}

	copyHeader(w.Header(), header)
	w.WriteHeader(status)
	_, _ = w.Write(respBody)
}

func isDataPath(path string) bool {
	_, ok := dataPathID(path)
	return ok
}

func dataPathID(path string) (string, bool) {
	id := strings.TrimPrefix(path, "/text2img/data/")
	if id == path || id == "" || strings.Contains(id, "/") {
		return "", false
	}
	return id, true
}

func (s *Server) handleData(w http.ResponseWriter, r *http.Request) {
	id, ok := dataPathID(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}

	backend, ok := s.lookup(id)
	if !ok {
		http.Error(w, "id not bound", http.StatusInternalServerError)
		return
	}

	redirect307(w, buildTargetURL(backend, r.URL))
}

func (s *Server) firstReachableBackend(ctx context.Context) (*url.URL, bool) {
	for _, backend := range s.addresses {
		if s.ping(ctx, backend) {
			return backend, true
		}
	}
	return nil, false
}

func (s *Server) ping(ctx context.Context, backend *url.URL) bool {
	host := backend.Host
	if _, _, err := net.SplitHostPort(host); err != nil {
		port := "80"
		if backend.Scheme == "https" {
			port = "443"
		}
		host = net.JoinHostPort(backend.Hostname(), port)
	}

	dialer := net.Dialer{Timeout: s.pingTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", host)
	if err != nil {
		log.Printf("ping %s failed: %v", backend.String(), err)
		return false
	}
	_ = conn.Close()
	return true
}

func (s *Server) forwardRequest(original *http.Request, target string, body []byte) ([]byte, int, http.Header, error) {
	req, err := http.NewRequestWithContext(original.Context(), original.Method, target, bytes.NewReader(body))
	if err != nil {
		return nil, 0, nil, err
	}
	copyHeader(req.Header, original.Header)
	req.ContentLength = int64(len(body))

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, 0, nil, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, 0, nil, err
	}
	return respBody, resp.StatusCode, resp.Header.Clone(), nil
}

func requestWantsJSON(body []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()

	var v any
	if err := decoder.Decode(&v); err != nil {
		return false
	}

	// Required format: {"json": true, ...}
	if m, ok := v.(map[string]any); ok {
		b, ok := m["json"].(bool)
		return ok && b
	}
	return false
}

func normalizedResponseID(body []byte) (string, bool) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()

	var root map[string]any
	if err := decoder.Decode(&root); err != nil {
		return "", false
	}

	data, ok := root["data"].(map[string]any)
	if !ok {
		return "", false
	}

	id, ok := responseIDString(data["id"])
	if !ok {
		return "", false
	}

	normalizedID := normalizeID(id)
	if normalizedID == "" {
		return "", false
	}

	return normalizedID, true
}

func responseIDString(idValue any) (string, bool) {
	if idValue == nil {
		return "", false
	}

	var id string
	switch v := idValue.(type) {
	case string:
		id = v
	case json.Number:
		id = v.String()
	case float64:
		id = strconv.FormatFloat(v, 'f', -1, 64)
	default:
		id = fmt.Sprint(v)
	}
	id = strings.TrimSpace(id)
	return id, id != ""
}

func normalizeID(id string) string {
	return strings.TrimPrefix(strings.TrimSpace(id), "data/")
}

func (s *Server) bind(id string, backend *url.URL) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bindings[id] = bindingEntry{
		backend:   backend,
		expiresAt: time.Now().Add(s.bindingTTL),
	}
}

func (s *Server) lookup(id string) (*url.URL, bool) {
	now := time.Now()

	s.mu.RLock()
	entry, ok := s.bindings[id]
	s.mu.RUnlock()
	if !ok {
		return nil, false
	}
	if now.Before(entry.expiresAt) {
		return entry.backend, true
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	latest, ok := s.bindings[id]
	if !ok {
		return nil, false
	}
	if now.Before(latest.expiresAt) {
		return latest.backend, true
	}

	delete(s.bindings, id)
	return nil, false
}

func (s *Server) cleanupExpiredBindings(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for range ticker.C {
		s.deleteExpiredBindings(time.Now())
	}
}

func (s *Server) deleteExpiredBindings(now time.Time) {
	expiredIDs := make([]string, 0, maxCleanupBatchSize)

	s.mu.RLock()
	scanned := 0
	for id, entry := range s.bindings {
		if !now.Before(entry.expiresAt) {
			expiredIDs = append(expiredIDs, id)
			if len(expiredIDs) >= maxCleanupBatchSize {
				break
			}
		}

		scanned++
		if scanned >= maxCleanupScanPerTick {
			break
		}
	}
	s.mu.RUnlock()

	if len(expiredIDs) == 0 {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range expiredIDs {
		entry, ok := s.bindings[id]
		if ok && !now.Before(entry.expiresAt) {
			delete(s.bindings, id)
		}
	}
}

func buildTargetURL(backend *url.URL, requestURL *url.URL) string {
	target := *backend
	target.Path = joinPath(backend.Path, requestURL.Path)
	target.RawPath = ""
	target.RawQuery = requestURL.RawQuery
	target.ForceQuery = requestURL.ForceQuery
	target.Fragment = ""
	return target.String()
}

func joinPath(basePath, requestPath string) string {
	base := url.URL{Scheme: "http", Host: "placeholder", Path: basePath}
	joined, err := url.JoinPath(base.String(), requestPath)
	if err == nil {
		parsed, parseErr := url.Parse(joined)
		if parseErr == nil && parsed.Path != "" {
			return parsed.Path
		}
	}

	basePath = strings.TrimRight(basePath, "/")
	requestPath = "/" + strings.TrimLeft(requestPath, "/")
	if basePath == "" {
		return requestPath
	}
	return basePath + requestPath
}

func redirect307(w http.ResponseWriter, target string) {
	w.Header().Set("Location", target)
	w.WriteHeader(http.StatusTemporaryRedirect)
}

func copyHeader(dst, src http.Header) {
	for k, values := range src {
		for _, v := range values {
			dst.Add(k, v)
		}
	}
}

func listenFromPort(port string) string {
	port = strings.TrimSpace(port)
	if port == "" {
		return ""
	}
	if strings.HasPrefix(port, ":") {
		return port
	}
	return ":" + port
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func joinURLs(urls []*url.URL) string {
	parts := make([]string, 0, len(urls))
	for _, u := range urls {
		parts = append(parts, u.String())
	}
	return strings.Join(parts, ", ")
}
