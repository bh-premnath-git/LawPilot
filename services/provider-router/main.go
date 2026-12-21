package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

type Capability struct {
	ID              string `json:"id"`
	ContractVersion string `json:"contractVersion"`
	Supported       bool   `json:"supported"`
}
type Manifest struct {
	ProviderID     string       `json:"providerId"`
	AdapterVersion string       `json:"adapterVersion"`
	Capabilities   []Capability `json:"capabilities"`
}
type Request struct {
	TenantID     string `json:"tenantId"`
	PrincipalID  string `json:"principalId"`
	ProviderID   string `json:"providerId"`
	CapabilityID string `json:"capabilityId"`
	ResourceID   string `json:"resourceId"`
	OperationID  string `json:"operationId"`
}
type Response struct {
	Status   string `json:"status"`
	Resource any    `json:"resource,omitempty"`
	Error    string `json:"error,omitempty"`
}

// Workload mTLS authentication: only a caller presenting a client certificate
// bound to the expected SPIFFE workload identity may reach an /internal/ route.
// Mirrors packages/workload.Identity; duplicated (stdlib-only, no new module
// dependency) because this legacy, non-default service should not take on the
// rest of that package's dependency graph for two small checks.
func trustDomain() string {
	if value := os.Getenv("WORKLOAD_TRUST_DOMAIN"); value != "" {
		return value
	}
	return "lawpilot.local"
}
func workloadIdentity(cert *x509.Certificate, expected string) bool {
	if cert.Subject.CommonName != expected {
		return false
	}
	domain := trustDomain()
	for _, uri := range cert.URIs {
		if uri.Scheme == "spiffe" && uri.Host == domain && uri.Path == "/"+expected && uri.RawQuery == "" && uri.Fragment == "" {
			return true
		}
	}
	return os.Getenv("APP_ENV") == "development" && os.Getenv("WORKLOAD_ALLOW_LEGACY_CN") == "true"
}

// authorizedCaller allows only integration-service, the service this legacy
// adapter was superseded by, to reach /internal/ routes.
func authorizedCaller(r *http.Request) bool {
	return r.TLS != nil && len(r.TLS.PeerCertificates) > 0 && workloadIdentity(r.TLS.PeerCertificates[0], "integration-service")
}
func roots(path string) (*x509.CertPool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data) {
		return nil, fmt.Errorf("invalid trust bundle")
	}
	return pool, nil
}
func serverTLSConfig(ca, cert, key string) (*tls.Config, error) {
	makeConfig := func() (*tls.Config, error) {
		pool, err := roots(ca)
		if err != nil {
			return nil, err
		}
		pair, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			return nil, err
		}
		return &tls.Config{MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool, Certificates: []tls.Certificate{pair}}, nil
	}
	initial, err := makeConfig()
	if err != nil {
		return nil, err
	}
	initial.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) { return makeConfig() }
	return initial, nil
}
func manifest(id string) (Manifest, bool) {
	switch id {
	case "mock":
		return Manifest{"mock", "0.1.0", []Capability{{"matter.read.v1", "1.0", true}}}, true
	case "clio-manage":
		return Manifest{"clio-manage", "0.1.0", []Capability{}}, true // No live API operations until OAuth adapter is implemented.
	default:
		return Manifest{}, false
	}
}
func jsonOut(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

type Matter struct {
	ID       string `json:"id"`
	TenantID string `json:"tenantId"`
	Title    string `json:"title"`
	Status   string `json:"status"`
}

var uuidPattern = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func newHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		jsonOut(w, 200, map[string]string{"service": "provider-router", "status": "up", "liveClio": "not_implemented"})
	})
	mux.HandleFunc("/internal/manifest/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			jsonOut(w, 405, Response{Error: "method_not_allowed"})
			return
		}
		if !authorizedCaller(r) {
			jsonOut(w, 401, Response{Error: "unauthorized"})
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/internal/manifest/")
		m, ok := manifest(id)
		if !ok {
			jsonOut(w, 404, Response{Error: "provider_not_found"})
			return
		}
		jsonOut(w, 200, m)
	})
	mux.HandleFunc("/internal/invoke", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			jsonOut(w, 405, Response{Error: "method_not_allowed"})
			return
		}
		if !authorizedCaller(r) {
			jsonOut(w, 401, Response{Error: "unauthorized"})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			jsonOut(w, 413, Response{Error: "request_too_large"})
			return
		}
		var in Request
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil || !uuidPattern.MatchString(in.TenantID) || strings.TrimSpace(in.PrincipalID) == "" || strings.TrimSpace(in.OperationID) == "" || !uuidPattern.MatchString(in.ResourceID) {
			jsonOut(w, 400, Response{Error: "invalid_request"})
			return
		}
		if dec.Decode(&struct{}{}) != io.EOF {
			jsonOut(w, 400, Response{Error: "invalid_request"})
			return
		}
		m, ok := manifest(in.ProviderID)
		if !ok {
			jsonOut(w, 422, Response{Error: "provider_unknown"})
			return
		}
		supported := false
		for _, c := range m.Capabilities {
			if c.ID == in.CapabilityID && c.Supported {
				supported = true
			}
		}
		if !supported {
			jsonOut(w, 422, Response{Error: "UNSUPPORTED_CAPABILITY"})
			return
		}
		// IMPORTANT: mock data only. In production resolve provider from tenant/resource ownership DB, not model-supplied hint.
		if in.ProviderID == "mock" && in.CapabilityID == "matter.read.v1" {
			jsonOut(w, 200, Response{Status: "ok", Resource: Matter{ID: in.ResourceID, TenantID: in.TenantID, Title: "Synthetic test matter", Status: "mock"}})
			return
		}
		jsonOut(w, 501, Response{Error: "NOT_IMPLEMENTED"})
	})
	return mux
}
func required(name string) string {
	value := os.Getenv(name)
	if value == "" {
		log.Fatalf("%s is required", name)
	}
	return value
}
func main() {
	tlsConfig, err := serverTLSConfig(required("GRPC_CA_FILE"), required("GRPC_SERVER_CERT_FILE"), required("GRPC_SERVER_KEY_FILE"))
	if err != nil {
		log.Fatal("mTLS configuration invalid")
	}
	addr := ":8082"
	fmt.Println("provider-router listening on", addr)
	server := &http.Server{Addr: addr, Handler: newHandler(), TLSConfig: tlsConfig, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second}
	log.Fatal(server.ListenAndServeTLS("", ""))
}
