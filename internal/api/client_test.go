package api

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRestApiClient_BasicAuth(t *testing.T) {
	handler := http.NewServeMux()
	handler.HandleFunc("/success", func(w http.ResponseWriter, r *http.Request) {
		username, password, ok := r.BasicAuth()
		if !ok || username != "testuser" || password != "testpassword" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"message": "success"}`))
	})

	server := httptest.NewTLSServer(handler)
	defer server.Close()

	client, diags := createBasicAuthClient(server.URL, server.Client())
	if diags.HasError() {
		t.Fatalf("failed to create basic auth client: %v", diags)
	}

	t.Run("GET /success", func(t *testing.T) {
		resp, diags := client.GetRequest("/success")
		if diags.HasError() {
			t.Fatalf("unexpected error: %v", diags)
		}
		if resp.StatusCode != http.StatusOK {
			t.Errorf("expected 200 OK, got %d", resp.StatusCode)
		}
	})
}

func TestRestApiClient_CertificateAuth(t *testing.T) {
	// Generate server cert
	serverCertPEM, serverKeyPEM, _, diags := generateSelfSignedCert()
	if diags.HasError() {
		t.Fatalf("server cert generation failed: %v", diags)
	}

	// Generate client cert
	clientCertPEM, clientKeyPEM, clientCert, diags := generateSelfSignedCert()
	if diags.HasError() {
		t.Fatalf("client cert generation failed: %v", diags)
	}

	// Create server that validates client cert
	clientCertPool := x509.NewCertPool()
	clientCertPool.AddCert(clientCert)

	serverTLSCert, err := tls.X509KeyPair(serverCertPEM, serverKeyPEM)
	if err != nil {
		t.Fatalf("invalid server cert/key: %v", err)
	}

	handler := http.NewServeMux()
	handler.HandleFunc("/secure", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"message": "secured"}`))
	})

	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{
		Certificates: []tls.Certificate{serverTLSCert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    clientCertPool,
	}
	server.StartTLS()
	defer server.Close()

	client, diags := createCertAuthClient(server.URL, serverCertPEM, clientCertPEM, clientKeyPEM)
	if diags.HasError() {
		t.Fatalf("failed to create cert auth client: %v", diags)
	}

	t.Run("GET /secure", func(t *testing.T) {
		resp, diags := client.GetRequest("/secure")
		if diags.HasError() {
			t.Fatalf("unexpected error: %v", diags)
		}
		if resp.StatusCode != http.StatusOK {
			t.Errorf("expected 200 OK, got %d", resp.StatusCode)
		}
	})
}

func TestRestApiClient_BothAuthProvidedFails(t *testing.T) {
	baseURL, _ := url.Parse("https://localhost")
	certPEM, keyPEM, _, _ := generateSelfSignedCert()
	// Provided both basic authentication(username/password) and certificate based authentication to the function
	client, diags := NewRestApiClient(nil, baseURL, "user", "pass", certPEM, certPEM, keyPEM, false)

	assert.Nil(t, client, "expected client to be nil when both auth methods are provided")
	assert.True(t, diags.HasError(), "expected diagnostics to have error")

	require.Len(t, diags, 1)
	assert.Contains(t, diags[0].Summary(), "Authentication")
	assert.Contains(t, diags[0].Detail(), "Cannot use both certificate-based and basic authentication simultaneously. Please choose one method.")
}

func TestRestApiClient_NoAuthProvidedFails(t *testing.T) {
	baseURL, _ := url.Parse("https://localhost")
	// Provided neither basic authentication(username/password) nor certificate based authentication to the function
	client, diags := NewRestApiClient(nil, baseURL, "", "", nil, nil, nil, false)
	assert.Nil(t, client)
	assert.True(t, diags.HasError(), "expected error for no auth provided")

	require.Len(t, diags, 1)
	assert.Contains(t, diags[0].Summary(), "Authentication")
	assert.Contains(t, diags[0].Detail(), "Either certificate-based or basic authentication must be provided.")
}

func TestRestApiClient_InvalidClientCertFails(t *testing.T) {
	baseURL, _ := url.Parse("https://localhost")
	// Generate invalid client certificate and key and provided to the function
	invalidPEM := []byte("not a valid pem")
	client, diags := NewRestApiClient(nil, baseURL, "", "", nil, invalidPEM, invalidPEM, false)

	assert.Nil(t, client)
	assert.True(t, diags.HasError(), "expected error for invalid client cert")

	require.Len(t, diags, 1)
	assert.Contains(t, diags[0].Summary(), "Missing CA Certificate")
	assert.Contains(t, diags[0].Detail(), "When using certificate-based authentication, a CA certificate must be provided.")
}

func TestRestApiClient_InvalidCACertFails(t *testing.T) {
	baseURL, _ := url.Parse("https://localhost")
	// Generate valid client certificate and key
	certPEM, keyPEM, _, _ := generateSelfSignedCert()
	// Generate invalid CA Certificate
	invalidCA := []byte("not valid pem")
	client, diags := NewRestApiClient(nil, baseURL, "", "", invalidCA, certPEM, keyPEM, false)

	assert.Nil(t, client)
	assert.True(t, diags.HasError(), "expected CA cert parse error")

	require.Len(t, diags, 1)
	assert.Contains(t, diags[0].Summary(), "CA Certificate")
	assert.Contains(t, diags[0].Detail(), "The provided CA certificate is not valid PEM-encoded data.")
}

// generateSelfSignedCert generates a self-signed TLS certificate and its private key.
func generateSelfSignedCert() (certPEM, keyPEM []byte, cert *x509.Certificate, diags diag.Diagnostics) {
	// Generate a new RSA private key with 2048-bit length
	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		diags.AddError("Private Key Generation Failed", fmt.Sprintf("failed to generate private key: %v", err))
		return nil, nil, nil, diags
	}

	// Create a certificate template with required fields
	template := x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject: pkix.Name{
			CommonName: "localhost",
		},
		NotBefore: time.Now().Add(-1 * time.Hour),
		NotAfter:  time.Now().Add(24 * time.Hour),

		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,

		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:    []string{"localhost"},
	}

	// Create a self-signed certificate using the template and the generated private key.
	// The template is being used for parent issuer certificate and the certificate itself since it is a self-signed certfificate.
	derBytes, err := x509.CreateCertificate(rand.Reader, &template, &template, &privKey.PublicKey, privKey)
	if err != nil {
		diags.AddError("Certificate Creation Failed", fmt.Sprintf("failed to create certificate: %v", err))
		return nil, nil, nil, diags
	}

	// Encode the certificate & private key to PEM format
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derBytes})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(privKey)})

	// Parse the DER-encoded certificate into an x509.Certificate object
	parsedCert, err := x509.ParseCertificate(derBytes)
	if err != nil {
		diags.AddError("Certificate Parsing Failed", fmt.Sprintf("failed to parse certificate: %v", err))
		return nil, nil, nil, diags
	}

	// Return the PEM-encoded certificate, key, and parsed certificate
	return certPEM, keyPEM, parsedCert, diags
}

func TestValidateResponse_SuccessCodes(t *testing.T) {
	successStatuses := []int{http.StatusOK, http.StatusCreated, http.StatusNoContent}

	for _, code := range successStatuses {
		resp := &http.Response{
			StatusCode: code,
			Body:       io.NopCloser(bytes.NewBuffer(nil)),
		}

		diags := validateResponse(resp)
		if diags != nil {
			t.Errorf("expected no error for status %d, got %v", code, diags)
		}
	}
}

func TestValidateResponse_ErrorWithValidJSON(t *testing.T) {
	body := `{"type":"BadRequest","message":"Invalid input"}`
	req, _ := http.NewRequest(http.MethodPost, "http://example.com/api", nil)

	resp := &http.Response{
		StatusCode: http.StatusBadRequest,
		Request:    req,
		Body:       io.NopCloser(bytes.NewBufferString(body)),
	}

	diags := validateResponse(resp)
	if !diags.HasError() {
		t.Fatalf("expected error diagnostics, got none")
	}

	got := diags[0].Summary() + ": " + diags[0].Detail()
	expected := "API Error: HTTP POST http://example.com/api failed with status 400: Invalid input"

	if got != expected {
		t.Errorf("expected %q, got %q", expected, got)
	}
}

func TestValidateResponse_ErrorWithInvalidJSON(t *testing.T) {
	body := `<<<garbage>>>`
	req, _ := http.NewRequest(http.MethodDelete, "http://example.com/delete", nil)

	resp := &http.Response{
		StatusCode: http.StatusInternalServerError,
		Request:    req,
		Body:       io.NopCloser(bytes.NewBufferString(body)),
	}

	diags := validateResponse(resp)
	if !diags.HasError() {
		t.Fatalf("expected error diagnostics, got none")
	}

	gotSummary := diags[0].Summary()
	expectedSummary := "API Error"
	if gotSummary != expectedSummary {
		t.Errorf("expected summary %q, got %q", expectedSummary, gotSummary)
	}

	if !strings.Contains(diags[0].Detail(), "<<<garbage>>>") {
		t.Errorf("expected raw response detail, got %q", diags[0].Detail())
	}
}

func createBasicAuthClient(serverURL string, httpClient *http.Client) (*RestApiClient, diag.Diagnostics) {
	var diags diag.Diagnostics
	baseURL, err := url.Parse(serverURL)
	if err != nil {
		diags.AddError("Invalid URL", fmt.Sprintf("invalid server URL: %v", diags))
		return nil, diags
	}

	return NewRestApiClient(httpClient, baseURL, "testuser", "testpassword", nil, nil, nil, false)
}

func createCertAuthClient(serverURL string, serverCACert, clientCert, clientKey []byte) (*RestApiClient, diag.Diagnostics) {
	var diags diag.Diagnostics
	baseURL, err := url.Parse(serverURL)
	if err != nil {
		diags.AddError("Invalid URL", fmt.Sprintf("invalid server URL: %v", diags))
		return nil, diags
	}

	return NewRestApiClient(nil, baseURL, "", "", serverCACert, clientCert, clientKey, false)
}

func TestRestApiClient_DoRequest_BinaryResponse(t *testing.T) {
	handler := http.NewServeMux()
	handler.HandleFunc("/cert", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pkix-cert")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte{0x01, 0x02, 0x03})
	})

	server := httptest.NewTLSServer(handler)
	defer server.Close()

	client, diags := createBasicAuthClient(server.URL, server.Client())
	require.False(t, diags.HasError())

	resp, diags := client.DoRequest(http.MethodGet, "/cert", nil, "application/pkix-cert", "")

	require.False(t, diags.HasError())
	body, _ := io.ReadAll(resp.Body)
	assert.Equal(t, []byte{0x01, 0x02, 0x03}, body)
}

func buildFinalURL(base *url.URL, endpoint string) string {
	endpointURL, _ := url.Parse(endpoint)

	baseCopy := *base
	baseCopy.Path = strings.TrimRight(baseCopy.Path, "/") + "/" + strings.TrimLeft(endpointURL.Path, "/")
	baseCopy.RawQuery = endpointURL.RawQuery

	return baseCopy.String()
}

func TestURLJoin_WithBasePath(t *testing.T) {
	base, _ := url.Parse("https://example.com/xp264-scc")

	result := buildFinalURL(base, "/api/v1/test")

	expected := "https://example.com/xp264-scc/api/v1/test"

	if result != expected {
		t.Fatalf("expected %s, got %s", expected, result)
	}
}

func TestURLJoin_NoBasePath(t *testing.T) {
	base, _ := url.Parse("https://example.com")

	result := buildFinalURL(base, "/api/v1/test")

	expected := "https://example.com/api/v1/test"

	if result != expected {
		t.Fatalf("expected %s, got %s", expected, result)
	}
}

func TestURLJoin_QueryParams(t *testing.T) {
	base, _ := url.Parse("https://example.com/xp264-scc")

	result := buildFinalURL(base, "/api/v1/test?foo=bar")

	expected := "https://example.com/xp264-scc/api/v1/test?foo=bar"

	if result != expected {
		t.Fatalf("expected %s, got %s", expected, result)
	}
}

func TestDoRequest_APIMPathPreserved(t *testing.T) {
	var receivedPath string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedPath = r.URL.Path
		w.WriteHeader(200)
	}))
	defer server.Close()

	base, _ := url.Parse(server.URL + "/xp264-scc")

	client := &RestApiClient{
		BaseURL: base,
		Client:  server.Client(),
	}

	_, diags := client.GetRequest("/api/v1/connector/version")
	if diags.HasError() {
		t.Fatalf("unexpected error: %v", diags)
	}

	expected := "/xp264-scc/api/v1/connector/version"

	if receivedPath != expected {
		t.Fatalf("expected path %s, got %s", expected, receivedPath)
	}
}

func TestDoRequest_NoBasePath(t *testing.T) {
	var receivedPath string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedPath = r.URL.Path
		w.WriteHeader(200)
	}))
	defer server.Close()

	base, _ := url.Parse(server.URL)

	client := &RestApiClient{
		BaseURL: base,
		Client:  server.Client(),
	}

	_, diags := client.GetRequest("/api/v1/connector/version")
	if diags.HasError() {
		t.Fatalf("unexpected error: %v", diags)
	}

	expected := "/api/v1/connector/version"

	if receivedPath != expected {
		t.Fatalf("expected path %s, got %s", expected, receivedPath)
	}
}

func TestDoRequest_QueryParamsPreserved(t *testing.T) {
	var receivedPath string
	var receivedQuery string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedPath = r.URL.Path
		receivedQuery = r.URL.RawQuery
		w.WriteHeader(200)
	}))
	defer server.Close()

	base, _ := url.Parse(server.URL + "/xp264-scc")

	client := &RestApiClient{
		BaseURL: base,
		Client:  server.Client(),
	}

	_, diags := client.GetRequest("/api/v1/test?foo=bar&x=1")
	require.False(t, diags.HasError())

	assert.Equal(t, "/xp264-scc/api/v1/test", receivedPath)
	assert.Equal(t, "foo=bar&x=1", receivedQuery)
}

func TestDoRequest_EmptyEndpoint(t *testing.T) {
	var receivedPath string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedPath = r.URL.Path
		w.WriteHeader(200)
	}))
	defer server.Close()

	base, _ := url.Parse(server.URL + "/xp264-scc")

	client := &RestApiClient{
		BaseURL: base,
		Client:  server.Client(),
	}

	_, diags := client.GetRequest("")
	require.False(t, diags.HasError())

	assert.Equal(t, "/xp264-scc/", receivedPath)
}

func TestDoRequest_NoLeadingSlash(t *testing.T) {
	var receivedPath string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedPath = r.URL.Path
		w.WriteHeader(200)
	}))
	defer server.Close()

	base, _ := url.Parse(server.URL + "/xp264-scc")

	client := &RestApiClient{
		BaseURL: base,
		Client:  server.Client(),
	}

	_, diags := client.GetRequest("api/v1/test")
	require.False(t, diags.HasError())

	assert.Equal(t, "/xp264-scc/api/v1/test", receivedPath)
}

func TestDoRequest_BaseQueryPreserved(t *testing.T) {
	var receivedQuery string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedQuery = r.URL.RawQuery
		w.WriteHeader(200)
	}))
	defer server.Close()

	base, _ := url.Parse(server.URL + "/xp264-scc?base=1")

	client := &RestApiClient{
		BaseURL: base,
		Client:  server.Client(),
	}

	_, diags := client.GetRequest("/api/v1/test?foo=bar")
	require.False(t, diags.HasError())

	// Decide behavior: override OR merge
	assert.Equal(t, "foo=bar", receivedQuery)
}

// --- PostRequest ---

func TestRestApiClient_PostRequest(t *testing.T) {
	var receivedMethod string

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedMethod = r.Method
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client, diags := createBasicAuthClient(server.URL, server.Client())
	require.False(t, diags.HasError())

	resp, diags := client.PostRequest("/resource", []byte(`{"key":"value"}`))

	require.False(t, diags.HasError())
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.MethodPost, receivedMethod)
}

// --- PutRequest ---

func TestRestApiClient_PutRequest(t *testing.T) {
	var receivedMethod string

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedMethod = r.Method
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client, diags := createBasicAuthClient(server.URL, server.Client())
	require.False(t, diags.HasError())

	resp, diags := client.PutRequest("/resource", []byte(`{"key":"value"}`))

	require.False(t, diags.HasError())
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.MethodPut, receivedMethod)
}

// --- DeleteRequest ---

func TestRestApiClient_DeleteRequest(t *testing.T) {
	var receivedMethod string

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedMethod = r.Method
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	client, diags := createBasicAuthClient(server.URL, server.Client())
	require.False(t, diags.HasError())

	resp, diags := client.DeleteRequest("/resource")

	require.False(t, diags.HasError())
	assert.Equal(t, http.StatusNoContent, resp.StatusCode)
	assert.Equal(t, http.MethodDelete, receivedMethod)
}

// --- PatchRequest ---

func TestRestApiClient_PatchRequest(t *testing.T) {
	var receivedMethod string

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedMethod = r.Method
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client, diags := createBasicAuthClient(server.URL, server.Client())
	require.False(t, diags.HasError())

	resp, diags := client.PatchRequest("/resource", []byte(`{"key":"value"}`))

	require.False(t, diags.HasError())
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, http.MethodPatch, receivedMethod)
}

// --- validatePEMBlock ---

func TestValidatePEMBlock_ValidPEM(t *testing.T) {
	certPEM, _, _, diags := generateSelfSignedCert()
	require.False(t, diags.HasError())

	pemDiags := validatePEMBlock(certPEM, "test certificate")
	assert.False(t, pemDiags.HasError())
}

func TestValidatePEMBlock_InvalidPEM(t *testing.T) {
	invalidPEM := []byte("this is not valid PEM data")

	pemDiags := validatePEMBlock(invalidPEM, "test certificate")
	require.True(t, pemDiags.HasError())
	assert.Contains(t, pemDiags[0].Summary(), "Invalid PEM Data")
	assert.Contains(t, pemDiags[0].Detail(), "test certificate")
}

// --- withTLSClient ---

// customRoundTripper is a non-*http.Transport RoundTripper used to test
// the fallback branch in withTLSClient.
type customRoundTripper struct{}

func (c *customRoundTripper) RoundTrip(_ *http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("not implemented")
}

func TestWithTLSClient_NilClient(t *testing.T) {
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}

	result := withTLSClient(nil, tlsConfig)

	require.NotNil(t, result)
	transport, ok := result.Transport.(*http.Transport)
	require.True(t, ok, "expected *http.Transport")
	assert.Equal(t, tlsConfig, transport.TLSClientConfig)
}

func TestWithTLSClient_NilTransport(t *testing.T) {
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	existing := &http.Client{} // Transport is nil

	result := withTLSClient(existing, tlsConfig)

	require.NotNil(t, result)
	transport, ok := result.Transport.(*http.Transport)
	require.True(t, ok, "expected *http.Transport")
	assert.Equal(t, tlsConfig, transport.TLSClientConfig)
}

func TestWithTLSClient_ExistingHTTPTransport(t *testing.T) {
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	originalTransport := &http.Transport{}
	existing := &http.Client{Transport: originalTransport}

	result := withTLSClient(existing, tlsConfig)

	require.NotNil(t, result)
	transport, ok := result.Transport.(*http.Transport)
	require.True(t, ok, "expected cloned *http.Transport")
	// The result transport must carry the TLS config we supplied.
	assert.Equal(t, tlsConfig, transport.TLSClientConfig)
	// The result transport must be a clone, not the original.
	assert.NotSame(t, originalTransport, transport)
}

func TestWithTLSClient_CustomTransport(t *testing.T) {
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	custom := &customRoundTripper{}
	existing := &http.Client{Transport: custom}

	result := withTLSClient(existing, tlsConfig)

	// When transport is not *http.Transport the client is returned unchanged.
	require.NotNil(t, result)
	assert.Equal(t, custom, result.Transport)
}

// --- cloneHTTPClient ---

func TestCloneHTTPClient_NilInput(t *testing.T) {
	clone := cloneHTTPClient(nil)
	require.NotNil(t, clone)
}

func TestCloneHTTPClient_CreatesIndependentPointer(t *testing.T) {
	original := &http.Client{}

	clone := cloneHTTPClient(original)

	require.NotSame(t, original, clone)
	// Mutating clone must not affect original.
	clone.Transport = &http.Transport{}
	assert.Nil(t, original.Transport)
}

func TestCloneHTTPClient_ClonesHTTPTransport(t *testing.T) {
	originalTransport := &http.Transport{}
	original := &http.Client{Transport: originalTransport}

	clone := cloneHTTPClient(original)

	require.NotSame(t, originalTransport, clone.Transport)
}

// --- Aliased provider TLS isolation (regression for HASI2026375-4788) ---
//
// Two NewRestApiClient calls that share the same base *http.Client must each
// get an independent transport.  Before the fix, withTLSClient wrote the new
// transport back to the shared pointer, so a second alias silently overwrote
// the first alias's TLS configuration.

func TestNewRestApiClient_DoesNotMutateSharedBaseClient(t *testing.T) {
	base := &http.Client{} // stand-in for http.DefaultClient
	baseURL, _ := url.Parse("https://example.com")

	_, diags := NewRestApiClient(base, baseURL, "user1", "pass1", nil, nil, nil, true)
	require.False(t, diags.HasError())

	_, diags = NewRestApiClient(base, baseURL, "user2", "pass2", nil, nil, nil, true)
	require.False(t, diags.HasError())

	// The shared base client must not have been touched.
	assert.Nil(t, base.Transport, "NewRestApiClient must not mutate the caller-supplied http.Client")
}

func TestNewRestApiClient_AliasedClientsHaveIndependentTransports(t *testing.T) {
	base := &http.Client{}
	baseURL, _ := url.Parse("https://example.com")

	client1, diags := NewRestApiClient(base, baseURL, "user1", "pass1", nil, nil, nil, true)
	require.False(t, diags.HasError())

	client2, diags := NewRestApiClient(base, baseURL, "user2", "pass2", nil, nil, nil, true)
	require.False(t, diags.HasError())

	require.NotSame(t, client1.Client, client2.Client)
	require.NotSame(t, client1.Client, base)
	require.NotSame(t, client2.Client, base)

	t1, ok1 := client1.Client.Transport.(*http.Transport)
	t2, ok2 := client2.Client.Transport.(*http.Transport)
	require.True(t, ok1)
	require.True(t, ok2)
	assert.NotSame(t, t1, t2, "each aliased provider must have its own transport")
}

func TestNewRestApiClient_RequiresHTTPS(t *testing.T) {
	certPEM, keyPEM, _, diags := generateSelfSignedCert()
	if diags.HasError() {
		t.Fatalf("generateSelfSignedCert() diagnostics = %v, want no error", diags)
	}

	for _, baseURL := range []*url.URL{
		nil,
		{Scheme: "http", Host: "example.com"},
		{Scheme: "ftp", Host: "example.com"},
		{Host: "example.com"},
		{Scheme: "https"},
	} {
		for _, auth := range []struct {
			name, username, password string
			cert, key                []byte
		}{
			{name: "basic", username: "admin", password: "secret"},
			{name: "certificate", cert: certPEM, key: keyPEM},
		} {
			t.Run(fmt.Sprintf("%v/%s", baseURL, auth.name), func(t *testing.T) {
				client, diags := NewRestApiClient(nil, baseURL, auth.username, auth.password, nil, auth.cert, auth.key, true)
				if client != nil || !diags.HasError() {
					t.Fatalf("NewRestApiClient(%v) = %v, %v, want nil client and error", baseURL, client, diags)
				}
				if diags[0].Summary() != "Invalid Cloud Connector Instance URL" {
					t.Errorf("NewRestApiClient(%v) diagnostics = %v, want invalid instance URL error", baseURL, diags)
				}
			})
		}
	}
}

func TestRestApiClient_RejectsHTTPSDowngrade(t *testing.T) {
	plaintext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("client followed redirect to plaintext HTTP endpoint")
		w.WriteHeader(http.StatusOK)
	}))
	defer plaintext.Close()
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plaintext.URL, http.StatusFound)
	}))
	defer secure.Close()
	client, diags := createBasicAuthClient(secure.URL, secure.Client())
	if diags.HasError() {
		t.Fatalf("createBasicAuthClient(HTTPS) = %v, want no error", diags)
	}
	resp, diags := client.GetRequest("/api/v1/connector/version")
	if resp != nil || !diags.HasError() {
		t.Fatalf("GetRequest(HTTPS redirect to HTTP) = %v, %v, want nil response and error", resp, diags)
	}
	if !strings.Contains(diags[0].Detail(), "scheme downgrade") {
		t.Errorf("GetRequest(HTTPS redirect to HTTP) diagnostics = %v, want scheme downgrade error", diags)
	}
}
