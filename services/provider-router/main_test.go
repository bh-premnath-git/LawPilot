package main

import (
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func callerCert(t *testing.T, identity string) *x509.Certificate {
	t.Helper()
	uri, err := url.Parse("spiffe://lawpilot.local/" + identity)
	if err != nil {
		t.Fatal(err)
	}
	return &x509.Certificate{Subject: pkix.Name{CommonName: identity}, URIs: []*url.URL{uri}}
}

func TestWorkloadIdentityRequiresBoundSPIFFEURIAndCN(t *testing.T) {
	t.Setenv("WORKLOAD_TRUST_DOMAIN", "lawpilot.local")
	cnOnly := &x509.Certificate{Subject: pkix.Name{CommonName: "integration-service"}}
	if workloadIdentity(cnOnly, "integration-service") {
		t.Fatal("CN-only certificate accepted")
	}
	bound := callerCert(t, "integration-service")
	if !workloadIdentity(bound, "integration-service") {
		t.Fatal("valid workload identity rejected")
	}
	if workloadIdentity(bound, "execution-worker") {
		t.Fatal("wrong workload identity accepted")
	}
}
func TestManifestDoesNotClaimClioSupport(t *testing.T) {
	c, ok := manifest("clio-manage")
	if !ok {
		t.Fatal("missing clio manifest")
	}
	if len(c.Capabilities) != 0 {
		t.Fatal("unimplemented Clio adapter advertises live capabilities")
	}
}
func TestInternalRoutesRejectCallersWithoutIntegrationServiceIdentity(t *testing.T) {
	handler := newHandler()
	t.Setenv("WORKLOAD_TRUST_DOMAIN", "lawpilot.local")
	noCert := httptest.NewRequest("GET", "/internal/manifest/mock", nil)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, noCert)
	if res.Code != 401 {
		t.Fatalf("no client cert: got %d want 401", res.Code)
	}
	wrongIdentity := httptest.NewRequest("GET", "/internal/manifest/mock", nil)
	wrongIdentity.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{callerCert(t, "execution-worker")}}
	res = httptest.NewRecorder()
	handler.ServeHTTP(res, wrongIdentity)
	if res.Code != 401 {
		t.Fatalf("wrong workload identity: got %d want 401", res.Code)
	}
	authorized := httptest.NewRequest("GET", "/internal/manifest/mock", nil)
	authorized.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{callerCert(t, "integration-service")}}
	res = httptest.NewRecorder()
	handler.ServeHTTP(res, authorized)
	if res.Code != 200 {
		t.Fatalf("authorized caller: got %d want 200: %s", res.Code, res.Body.String())
	}
}
func TestInvokeRejectsTrailingJSONAndInvalidTenant(t *testing.T) {
	handler := newHandler()
	valid := `{"tenantId":"11111111-1111-4111-8111-111111111111","principalId":"user","providerId":"mock","capabilityId":"matter.read.v1","resourceId":"22222222-2222-4222-8222-222222222222","operationId":"read-1"}`
	for _, test := range []struct {
		body   string
		status int
	}{{valid, 200}, {valid + ` {"extra":true}`, 400}, {strings.Replace(valid, "11111111-1111-4111-8111-111111111111", "bad", 1), 400}, {strings.Replace(valid, "matter.read.v1", "arbitrary.write.v1", 1), 422}} {
		req := httptest.NewRequest("POST", "/internal/invoke", strings.NewReader(test.body))
		req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{callerCert(t, "integration-service")}}
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != test.status {
			t.Fatalf("got %d want %d: %s", res.Code, test.status, res.Body.String())
		}
	}
}
