package managers

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	loxiapi "github.com/loxilb-io/kube-loxilb/pkg/api"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"loxilb.io/loxilb-ingress-manager/pkg/cert"
)

// mtlsIngress is the web Ingress, without spec.tls, with the given annotations.
func mtlsIngress(annotations map[string]string) *netv1.Ingress {
	ing := testIngress("/", 1)
	ing.Annotations = annotations
	return ing
}

func opaqueSecret(name string, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNs, Name: name},
		Type:       corev1.SecretTypeOpaque,
		Data:       data,
	}
}

// newMtlsTestReconciler builds a reconciler whose certificate files go to a temporary directory.
func newMtlsTestReconciler(t *testing.T, objs ...client.Object) (*LoxilbIngressReconciler, string) {
	t.Helper()
	r := newTestReconciler(t, objs...)
	dir := t.TempDir()
	r.CertManager = cert.NewManager(r.Client, r.LoxiClient)
	r.CertManager.CertDir = dir
	return r, dir
}

// mtlsDir is the directory that holds the mTLS files of the Ingress.
func mtlsDir(certDir, ingress string) string {
	return filepath.Join(certDir, "client", testNs, ingress)
}

func backendFile(certDir, name string) string {
	return filepath.Join(mtlsDir(certDir, "web"), "backend", name)
}

func assertFile(t *testing.T, path string, want []byte, mode os.FileMode) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s holds %q, want %q", path, got, want)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != mode {
		t.Errorf("%s has mode %v, want %v", path, info.Mode().Perm(), mode)
	}
}

func assertNoPath(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("%s exists (stat error %v), want it absent", path, err)
	}
}

func assertErrorContains(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("no error, want one containing %q", want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q, want one containing %q", err, want)
	}
}

func boolPtr(b bool) *bool { return &b }

const (
	frontendSecretName = "client-ca"
	backendCASecret    = "backend-ca"
	backendClientName  = "backend-client"
)

func TestMtlsFrontendConfig(t *testing.T) {
	ca, caKey := testKeyPair(t, "client-ca")
	serverCert, _ := testKeyPair(t, "server")
	bundle := append(append([]byte{}, ca...), serverCert...)

	required := func(extra map[string]string) map[string]string {
		a := map[string]string{
			mtlsFrontendModeAnnotation:   "required",
			mtlsFrontendSecretAnnotation: frontendSecretName,
		}
		for k, v := range extra {
			a[k] = v
		}
		return a
	}
	caSecret := opaqueSecret(frontendSecretName, map[string][]byte{"client-ca.crt": ca})

	tests := []struct {
		name        string
		annotations map[string]string
		secret      *corev1.Secret
		wantErr     string
		wantNil     bool
		wantMode    string
		wantCA      []byte
		wantCN      *bool
		wantPattern string
	}{
		{name: "no annotations", wantNil: true},
		{name: "disabled", annotations: map[string]string{mtlsFrontendModeAnnotation: "disabled", mtlsFrontendSecretAnnotation: frontendSecretName}, secret: caSecret, wantNil: true},
		{name: "empty mode", annotations: map[string]string{mtlsFrontendModeAnnotation: ""}, wantNil: true},
		{name: "unknown mode", annotations: map[string]string{mtlsFrontendModeAnnotation: "strict"}, wantErr: "invalid mtls-frontend-mode"},
		{name: "mode is case sensitive", annotations: map[string]string{mtlsFrontendModeAnnotation: "Required"}, wantErr: "invalid mtls-frontend-mode"},
		{name: "no secret annotation", annotations: map[string]string{mtlsFrontendModeAnnotation: "required"}, wantErr: "mtls-frontend-secret is required"},
		{name: "secret not found", annotations: required(nil), wantErr: "failed to get secret"},
		{
			name:        "secret without a CA",
			annotations: required(nil),
			secret:      opaqueSecret(frontendSecretName, map[string][]byte{"tls.crt": ca}),
			wantErr:     "does not contain 'client-ca.crt' or 'server.crt'",
		},
		{
			name:        "empty client-ca.crt",
			annotations: required(nil),
			secret:      opaqueSecret(frontendSecretName, map[string][]byte{"client-ca.crt": {}}),
			wantErr:     "does not contain 'client-ca.crt' or 'server.crt'",
		},
		{
			name:        "CA that isn't PEM",
			annotations: required(nil),
			secret:      opaqueSecret(frontendSecretName, map[string][]byte{"client-ca.crt": []byte("not a certificate")}),
			wantErr:     "client CA must hold PEM certificates only",
		},
		{
			name:        "key instead of a CA",
			annotations: required(nil),
			secret:      opaqueSecret(frontendSecretName, map[string][]byte{"client-ca.crt": caKey}),
			wantErr:     "client CA must hold PEM certificates only",
		},
		{
			name:        "text after the CA",
			annotations: required(nil),
			secret:      opaqueSecret(frontendSecretName, map[string][]byte{"client-ca.crt": append(append([]byte{}, ca...), "trailing text\n"...)}),
			wantErr:     "client CA must hold PEM certificates only",
		},
		{
			name:        "certificate PEM that doesn't parse",
			annotations: required(nil),
			secret: opaqueSecret(frontendSecretName, map[string][]byte{
				"client-ca.crt": []byte("-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"),
			}),
			wantErr: "client CA holds an invalid certificate",
		},
		{name: "required", annotations: required(nil), secret: caSecret, wantMode: "required", wantCA: ca},
		{
			name:        "CA bundle",
			annotations: required(nil),
			secret:      opaqueSecret(frontendSecretName, map[string][]byte{"client-ca.crt": bundle}),
			wantMode:    "required",
			wantCA:      bundle,
		},
		{
			name:        "optional",
			annotations: map[string]string{mtlsFrontendModeAnnotation: "optional", mtlsFrontendSecretAnnotation: frontendSecretName},
			secret:      caSecret,
			wantMode:    "optional",
			wantCA:      ca,
		},
		{
			name:        "client-ca.crt before server.crt",
			annotations: required(nil),
			secret:      opaqueSecret(frontendSecretName, map[string][]byte{"client-ca.crt": ca, "server.crt": serverCert}),
			wantMode:    "required",
			wantCA:      ca,
		},
		{
			name:        "server.crt when client-ca.crt is missing",
			annotations: required(nil),
			secret:      opaqueSecret(frontendSecretName, map[string][]byte{"server.crt": serverCert}),
			wantMode:    "required",
			wantCA:      serverCert,
		},
		{
			name:        "CN check without a pattern",
			annotations: required(map[string]string{mtlsFrontendRequireCnAnnotation: "true"}),
			secret:      caSecret,
			wantErr:     "mtls-frontend-cn-pattern is required",
		},
		{
			name: "CN check with a pattern",
			annotations: required(map[string]string{
				mtlsFrontendRequireCnAnnotation: "true",
				mtlsFrontendCnPatternAnnotation: "*.corp.example.com",
			}),
			secret:      caSecret,
			wantMode:    "required",
			wantCA:      ca,
			wantCN:      boolPtr(true),
			wantPattern: "*.corp.example.com",
		},
		{
			name:        "pattern without the CN check",
			annotations: required(map[string]string{mtlsFrontendCnPatternAnnotation: "*.corp.example.com"}),
			secret:      caSecret,
			wantMode:    "required",
			wantCA:      ca,
		},
		{
			name: "CN check other than true",
			annotations: required(map[string]string{
				mtlsFrontendRequireCnAnnotation: "yes",
				mtlsFrontendCnPatternAnnotation: "*.corp.example.com",
			}),
			secret:   caSecret,
			wantMode: "required",
			wantCA:   ca,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objs := []client.Object{}
			if tt.secret != nil {
				objs = append(objs, tt.secret.DeepCopy())
			}
			r, dir := newMtlsTestReconciler(t, objs...)

			got, err := r.getMtlsFrontendConfig(context.Background(), mtlsIngress(tt.annotations))
			if tt.wantErr != "" {
				assertErrorContains(t, err, tt.wantErr)
				if got != nil {
					t.Errorf("config = %+v with the error, want none", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantNil {
				if got != nil {
					t.Fatalf("config = %+v, want none", got)
				}
				assertNoPath(t, mtlsDir(dir, "web"))
				return
			}
			if got == nil {
				t.Fatal("no config, want one")
			}

			if got.ClientCertMode == nil || *got.ClientCertMode != tt.wantMode {
				t.Errorf("client_cert_mode = %v, want %q", got.ClientCertMode, tt.wantMode)
			}
			// The CA goes in the rule; no file is written for it.
			if want := base64.StdEncoding.EncodeToString(tt.wantCA); got.ClientCaCertData != want {
				t.Errorf("client_ca_cert_data = %q, want %q", got.ClientCaCertData, want)
			}
			if got.ClientCaPath != "" {
				t.Errorf("client_ca_path = %q, want none", got.ClientCaPath)
			}
			assertNoPath(t, mtlsDir(dir, "web"))
			if !boolPtrEqual(got.RequireClientCn, tt.wantCN) {
				t.Errorf("require_client_cn = %v, want %v", got.RequireClientCn, tt.wantCN)
			}
			if got.ClientCnPattern != tt.wantPattern {
				t.Errorf("client_cn_pattern = %q, want %q", got.ClientCnPattern, tt.wantPattern)
			}
		})
	}
}

func TestMtlsBackendConfig(t *testing.T) {
	ca, _ := testKeyPair(t, "backend-ca")
	clientCert, clientKey := testKeyPair(t, "loxilb-client")

	verify := func(extra map[string]string) map[string]string {
		a := map[string]string{mtlsBackendVerifyAnnotation: "true"}
		for k, v := range extra {
			a[k] = v
		}
		return a
	}
	withCA := map[string]string{mtlsBackendCaSecretAnnotation: backendCASecret}
	withClient := map[string]string{mtlsBackendClientSecretAnnotation: backendClientName}
	caSecret := opaqueSecret(backendCASecret, map[string][]byte{"backend-ca.crt": ca})
	clientSecret := tlsSecret(backendClientName, clientCert, clientKey)

	tests := []struct {
		name        string
		annotations map[string]string
		secrets     []*corev1.Secret
		wantErr     string
		wantNil     bool
		wantCA      []byte
		wantCert    []byte
		wantKey     []byte
	}{
		{name: "no annotations", wantNil: true},
		{name: "verify false", annotations: map[string]string{mtlsBackendVerifyAnnotation: "false"}, wantNil: true},
		{name: "verify is case sensitive", annotations: map[string]string{mtlsBackendVerifyAnnotation: "True"}, wantNil: true},
		{name: "verify without secrets", annotations: verify(nil)},
		{name: "CA", annotations: verify(withCA), secrets: []*corev1.Secret{caSecret}, wantCA: ca},
		{
			name:        "CA from server.crt",
			annotations: verify(withCA),
			secrets:     []*corev1.Secret{opaqueSecret(backendCASecret, map[string][]byte{"server.crt": ca})},
			wantCA:      ca,
		},
		{name: "CA secret not found", annotations: verify(withCA), wantErr: "failed to get backend CA secret"},
		{
			// cert-manager puts the issuer's CA under ca.crt, which isn't read.
			name:        "CA secret without a CA",
			annotations: verify(withCA),
			secrets:     []*corev1.Secret{opaqueSecret(backendCASecret, map[string][]byte{"ca.crt": ca})},
			wantErr:     "does not contain 'backend-ca.crt' or 'server.crt'",
		},
		{name: "client certificate", annotations: verify(withClient), secrets: []*corev1.Secret{clientSecret}, wantCert: clientCert, wantKey: clientKey},
		{
			name:        "client certificate from server.crt and server.key",
			annotations: verify(withClient),
			secrets: []*corev1.Secret{opaqueSecret(backendClientName, map[string][]byte{
				"server.crt": clientCert,
				"server.key": clientKey,
			})},
			wantCert: clientCert,
			wantKey:  clientKey,
		},
		{name: "client secret not found", annotations: verify(withClient), wantErr: "failed to get backend client secret"},
		{
			name:        "client secret without a key",
			annotations: verify(withClient),
			secrets:     []*corev1.Secret{opaqueSecret(backendClientName, map[string][]byte{"tls.crt": clientCert})},
			wantErr:     "does not contain 'tls.key' or 'server.key'",
		},
		{
			name:        "client secret without a certificate",
			annotations: verify(withClient),
			secrets:     []*corev1.Secret{opaqueSecret(backendClientName, map[string][]byte{"tls.key": clientKey})},
			wantErr:     "does not contain 'tls.crt' or 'server.crt'",
		},
		{
			name: "CA and client certificate",
			annotations: verify(map[string]string{
				mtlsBackendCaSecretAnnotation:     backendCASecret,
				mtlsBackendClientSecretAnnotation: backendClientName,
			}),
			secrets:  []*corev1.Secret{caSecret, clientSecret},
			wantCA:   ca,
			wantCert: clientCert,
			wantKey:  clientKey,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objs := []client.Object{}
			for _, s := range tt.secrets {
				objs = append(objs, s.DeepCopy())
			}
			r, dir := newMtlsTestReconciler(t, objs...)

			got, err := r.getMtlsBackendConfig(context.Background(), mtlsIngress(tt.annotations))
			if tt.wantErr != "" {
				assertErrorContains(t, err, tt.wantErr)
				if got != nil {
					t.Errorf("config = %+v with the error, want none", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantNil {
				if got != nil {
					t.Fatalf("config = %+v, want none", got)
				}
				assertNoPath(t, mtlsDir(dir, "web"))
				return
			}
			if got == nil {
				t.Fatal("no config, want one")
			}

			if got.VerifyServerCert == nil || !*got.VerifyServerCert {
				t.Errorf("verify_server_cert = %v, want true", got.VerifyServerCert)
			}
			if got.ClientCertData != "" || got.ClientKeyData != "" {
				t.Errorf("certificate data is set, want only the paths")
			}

			// A file is written, and its path given, only for what the Secrets provide.
			files := []struct {
				path, want string
				data       []byte
				mode       os.FileMode
			}{
				{got.BackendCaPath, backendFile(dir, "backend-ca.crt"), tt.wantCA, 0o644},
				{got.ClientCertPath, backendFile(dir, "client.crt"), tt.wantCert, 0o644},
				{got.ClientKeyPath, backendFile(dir, "client.key"), tt.wantKey, 0o600},
			}
			for _, f := range files {
				if f.data == nil {
					if f.path != "" {
						t.Errorf("path %q is set, want none", f.path)
					}
					assertNoPath(t, f.want)
					continue
				}
				if f.path != f.want {
					t.Errorf("path = %q, want %q", f.path, f.want)
				}
				assertFile(t, f.want, f.data, f.mode)
			}
		})
	}
}

func TestMtlsFrontendChanged(t *testing.T) {
	base := func() *loxiapi.MtlsFrontend {
		mode := "required"
		return &loxiapi.MtlsFrontend{
			ClientCertMode:   &mode,
			ClientCaCertData: "Y2EtMQ==",
			RequireClientCn:  boolPtr(true),
			ClientCnPattern:  "*.corp.example.com",
		}
	}
	with := func(change func(*loxiapi.MtlsFrontend)) *loxiapi.MtlsFrontend {
		m := base()
		change(m)
		return m
	}
	noCN := func(requireCn *bool) *loxiapi.MtlsFrontend {
		return with(func(m *loxiapi.MtlsFrontend) { m.RequireClientCn = requireCn; m.ClientCnPattern = "" })
	}

	tests := []struct {
		name              string
		existing, desired *loxiapi.MtlsFrontend
		want              bool
	}{
		{"both unset", nil, nil, false},
		{"added", nil, base(), true},
		{"removed", base(), nil, true},
		{"same", base(), base(), false},
		{"mode", base(), with(func(m *loxiapi.MtlsFrontend) { m.ClientCertMode = strPtr("optional") }), true},
		{"mode unset", base(), with(func(m *loxiapi.MtlsFrontend) { m.ClientCertMode = nil }), true},
		{"CA data", base(), with(func(m *loxiapi.MtlsFrontend) { m.ClientCaCertData = "Y2EtMg==" }), true},
		// A rule installed by an earlier build named a file of ours.
		{"CA path of an earlier build", with(func(m *loxiapi.MtlsFrontend) {
			m.ClientCaPath = "/opt/loxilb/cert/client/default/web/frontend/client-ca.crt"
			m.ClientCaCertData = ""
		}), base(), true},
		// A loxilb that takes the client CA by certificate ID.
		{"CA by ID instead of data", base(), frontendByCertID(base()), true},
		{"same CA ID", frontendByCertID(base()), frontendByCertID(base()), false},
		{"CA ID", frontendByCertID(base()), with(func(m *loxiapi.MtlsFrontend) { m.ClientCaCertData = ""; m.ClientCaCertId = "other" }), true},
		{"CN check off", base(), with(func(m *loxiapi.MtlsFrontend) { m.RequireClientCn = boolPtr(false) }), true},
		{"CN check unset", base(), with(func(m *loxiapi.MtlsFrontend) { m.RequireClientCn = nil }), true},
		// loxilb lists the flag as false when it wasn't sent.
		{"CN check listed false, sent unset", noCN(boolPtr(false)), noCN(nil), false},
		{"CN check listed true, sent unset", noCN(boolPtr(true)), noCN(nil), true},
		{"CN pattern", base(), with(func(m *loxiapi.MtlsFrontend) { m.ClientCnPattern = "*.example.com" }), true},
	}

	for _, tt := range tests {
		if got := mtlsFrontendChanged(tt.existing, tt.desired); got != tt.want {
			t.Errorf("%s: changed = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestMtlsBackendChanged(t *testing.T) {
	base := func() *loxiapi.MtlsBackend {
		return &loxiapi.MtlsBackend{
			VerifyServerCert: boolPtr(true),
			BackendCaPath:    "/opt/loxilb/cert/client/default/web/backend/backend-ca.crt",
			ClientCertPath:   "/opt/loxilb/cert/client/default/web/backend/client.crt",
			ClientKeyPath:    "/opt/loxilb/cert/client/default/web/backend/client.key",
		}
	}
	with := func(change func(*loxiapi.MtlsBackend)) *loxiapi.MtlsBackend {
		m := base()
		change(m)
		return m
	}

	tests := []struct {
		name              string
		existing, desired *loxiapi.MtlsBackend
		want              bool
	}{
		{"both unset", nil, nil, false},
		{"added", nil, base(), true},
		{"removed", base(), nil, true},
		{"same", base(), base(), false},
		{"verify off", base(), with(func(m *loxiapi.MtlsBackend) { m.VerifyServerCert = boolPtr(false) }), true},
		{"verify unset", base(), with(func(m *loxiapi.MtlsBackend) { m.VerifyServerCert = nil }), true},
		{"CA path", base(), with(func(m *loxiapi.MtlsBackend) { m.BackendCaPath = "" }), true},
		{"client certificate path", base(), with(func(m *loxiapi.MtlsBackend) { m.ClientCertPath = "" }), true},
		{"client key path", base(), with(func(m *loxiapi.MtlsBackend) { m.ClientKeyPath = "" }), true},
	}

	for _, tt := range tests {
		if got := mtlsBackendChanged(tt.existing, tt.desired); got != tt.want {
			t.Errorf("%s: changed = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// installedRule returns the only rule in loxilb.
func installedRule(t *testing.T, lb *fakeLoxilb) loxiapi.LoadBalancerService {
	t.Helper()
	lb.mu.Lock()
	defer lb.mu.Unlock()
	if len(lb.rules) != 1 {
		names := []string{}
		for _, rule := range lb.rules {
			names = append(names, rule.Service.Name)
		}
		t.Fatalf("loxilb has %d rules %v, want 1", len(lb.rules), names)
	}
	return lb.rules[0].Service
}

func ruleCount(lb *fakeLoxilb) int {
	lb.mu.Lock()
	defer lb.mu.Unlock()
	return len(lb.rules)
}

// mtlsSecrets are the Secrets every mTLS annotation of the web Ingress can refer to.
func mtlsSecrets(t *testing.T) []client.Object {
	t.Helper()
	frontendCA, _ := testKeyPair(t, "client-ca")
	backendCA, _ := testKeyPair(t, "backend-ca")
	clientCert, clientKey := testKeyPair(t, "loxilb-client")
	return []client.Object{
		opaqueSecret(frontendSecretName, map[string][]byte{"client-ca.crt": frontendCA}),
		opaqueSecret(backendCASecret, map[string][]byte{"backend-ca.crt": backendCA}),
		tlsSecret(backendClientName, clientCert, clientKey),
	}
}

var (
	frontendRequired = map[string]string{
		mtlsFrontendModeAnnotation:   "required",
		mtlsFrontendSecretAnnotation: frontendSecretName,
	}
	backendVerify = map[string]string{
		mtlsBackendVerifyAnnotation:       "true",
		mtlsBackendCaSecretAnnotation:     backendCASecret,
		mtlsBackendClientSecretAnnotation: backendClientName,
	}
)

func merged(maps ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, m := range maps {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

func TestMtlsRule(t *testing.T) {
	tests := []struct {
		name         string
		annotations  map[string]string
		wantName     string
		wantPort     uint16
		wantSecurity int32
		wantFrontend bool
		wantBackend  bool
	}{
		{name: "no mTLS", wantName: "default_web", wantPort: 80},
		{
			name:        "frontend disabled",
			annotations: map[string]string{mtlsFrontendModeAnnotation: "disabled"},
			wantName:    "default_web",
			wantPort:    80,
		},
		{
			name:        "backend verify false",
			annotations: map[string]string{mtlsBackendVerifyAnnotation: "false"},
			wantName:    "default_web",
			wantPort:    80,
		},
		// The client certificate is checked in the TLS handshake, so the rule is HTTPS even
		// without spec.tls.
		{name: "frontend", annotations: frontendRequired, wantName: "default_web_https", wantPort: 443, wantSecurity: 1, wantFrontend: true},
		{name: "backend", annotations: backendVerify, wantName: "default_web_https", wantPort: 443, wantSecurity: 2, wantBackend: true},
		{
			name:         "frontend and backend",
			annotations:  merged(frontendRequired, backendVerify),
			wantName:     "default_web_https",
			wantPort:     443,
			wantSecurity: 2,
			wantFrontend: true,
			wantBackend:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ing := mtlsIngress(tt.annotations)
			pod := newTLSTestPod(t, append(mtlsSecrets(t), ing)...)

			reconcileOK(t, pod.r, "web")
			rule := installedRule(t, pod.loxilb)

			if rule.Name != tt.wantName || rule.Port != tt.wantPort || rule.Security != tt.wantSecurity {
				t.Errorf("rule %s port %d security %d, want %s port %d security %d",
					rule.Name, rule.Port, rule.Security, tt.wantName, tt.wantPort, tt.wantSecurity)
			}
			if (rule.MtlsFrontend != nil) != tt.wantFrontend {
				t.Errorf("mtls_frontend = %+v, want set: %v", rule.MtlsFrontend, tt.wantFrontend)
			}
			if rule.MtlsFrontend != nil {
				want := base64.StdEncoding.EncodeToString(secretData(t, pod.r.Client, frontendSecretName, "client-ca.crt"))
				if rule.MtlsFrontend.ClientCaCertData != want || rule.MtlsFrontend.ClientCaPath != "" {
					t.Errorf("client CA in the rule: data %q path %q, want the Secret's CA and no path",
						rule.MtlsFrontend.ClientCaCertData, rule.MtlsFrontend.ClientCaPath)
				}
			}
			if (rule.MtlsBackend != nil) != tt.wantBackend {
				t.Errorf("mtls_backend = %+v, want set: %v", rule.MtlsBackend, tt.wantBackend)
			}

			// Path ownership works out the rule's port without reading Secrets; it has to agree.
			want := []rulePath{rulePathOf(rule)}
			if got := pod.r.ingressRulePaths(ing); len(got) != 1 || got[0] != want[0] {
				t.Errorf("ingressRulePaths = %v, want %v", got, want)
			}

			// Nothing changed, so the rule isn't installed again.
			reconcileOK(t, pod.r, "web")
			if got := ruleCreates(pod.loxilb); got != 1 {
				t.Errorf("rule was created %d times, want once", got)
			}
			assertMark(t, getIngress(t, pod.r.Client), pod.markKey, "1")
		})
	}
}

func TestMtlsAnnotationChangeReinstallsRule(t *testing.T) {
	ctx := context.Background()
	pod := newTLSTestPod(t, append(mtlsSecrets(t), mtlsIngress(merged(frontendRequired)))...)
	c := pod.r.Client

	reconcileOK(t, pod.r, "web")
	if mode := installedRule(t, pod.loxilb).MtlsFrontend.ClientCertMode; mode == nil || *mode != "required" {
		t.Fatalf("client_cert_mode = %v, want required", mode)
	}

	ing := getIngress(t, c)
	ing.Annotations[mtlsFrontendModeAnnotation] = "optional"
	if err := c.Update(ctx, ing); err != nil {
		t.Fatal(err)
	}
	reconcileOK(t, pod.r, "web")
	if mode := installedRule(t, pod.loxilb).MtlsFrontend.ClientCertMode; mode == nil || *mode != "optional" {
		t.Fatalf("client_cert_mode = %v, want optional", mode)
	}
	if got := ruleCreates(pod.loxilb); got != 2 {
		t.Fatalf("rule was created %d times, want twice", got)
	}

	// Without mTLS the HTTPS rule goes away and an HTTP one takes its place.
	ing = getIngress(t, c)
	delete(ing.Annotations, mtlsFrontendModeAnnotation)
	delete(ing.Annotations, mtlsFrontendSecretAnnotation)
	if err := c.Update(ctx, ing); err != nil {
		t.Fatal(err)
	}
	reconcileOK(t, pod.r, "web")
	rule := installedRule(t, pod.loxilb)
	if rule.Name != "default_web" || rule.Port != 80 || rule.Security != 0 || rule.MtlsFrontend != nil {
		t.Fatalf("rule %s port %d security %d mtls_frontend %+v, want default_web port 80 security 0 without mTLS",
			rule.Name, rule.Port, rule.Security, rule.MtlsFrontend)
	}
}

// When the client certificate check can't be set up, the Ingress isn't served at all rather
// than served without the check.
func TestMtlsMissingSecretRemovesRules(t *testing.T) {
	ctx := context.Background()
	objs := append(mtlsSecrets(t), mtlsIngress(merged(frontendRequired)))
	pod := newTLSTestPod(t, objs...)
	c := pod.r.Client

	reconcileOK(t, pod.r, "web")
	if got := ruleCount(pod.loxilb); got != 1 {
		t.Fatalf("loxilb has %d rules, want 1", got)
	}
	assertMark(t, getIngress(t, c), pod.markKey, "1")

	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: testNs, Name: frontendSecretName}}
	if err := c.Delete(ctx, secret); err != nil {
		t.Fatal(err)
	}
	_, err := pod.r.Reconcile(ctx, webReq)
	assertErrorContains(t, err, "mTLS frontend")
	if got := ruleCount(pod.loxilb); got != 0 {
		t.Fatalf("loxilb has %d rules, want none", got)
	}
	assertMark(t, getIngress(t, c), pod.markKey, "")
}

func updateSecret(t *testing.T, c client.Client, name string, data map[string][]byte) {
	t.Helper()
	secret := &corev1.Secret{}
	if err := c.Get(context.Background(), reqFor(name).NamespacedName, secret); err != nil {
		t.Fatal(err)
	}
	secret.Data = data
	if err := c.Update(context.Background(), secret); err != nil {
		t.Fatal(err)
	}
}

func secretData(t *testing.T, c client.Client, name, key string) []byte {
	t.Helper()
	secret := &corev1.Secret{}
	if err := c.Get(context.Background(), reqFor(name).NamespacedName, secret); err != nil {
		t.Fatal(err)
	}
	return secret.Data[key]
}

// A new client CA in the Secret has the rule installed again with it, once.
func TestMtlsClientCAUpdateReinstallsRule(t *testing.T) {
	pod := newTLSTestPod(t, append(mtlsSecrets(t), mtlsIngress(merged(frontendRequired)))...)
	c := pod.r.Client

	reconcileOK(t, pod.r, "web")
	reconcileOK(t, pod.r, "web")
	if got := ruleCreates(pod.loxilb); got != 1 {
		t.Fatalf("rule was created %d times, want once", got)
	}

	newCA, _ := testKeyPair(t, "client-ca-2")
	updateSecret(t, c, frontendSecretName, map[string][]byte{"client-ca.crt": newCA})

	reconcileOK(t, pod.r, "web")
	if got, want := installedRule(t, pod.loxilb).MtlsFrontend.ClientCaCertData, base64.StdEncoding.EncodeToString(newCA); got != want {
		t.Fatalf("client_ca_cert_data = %q, want the new CA %q", got, want)
	}
	if got := ruleCreates(pod.loxilb); got != 2 {
		t.Fatalf("rule was created %d times, want twice", got)
	}

	reconcileOK(t, pod.r, "web")
	if got := ruleCreates(pod.loxilb); got != 2 {
		t.Fatalf("rule was created %d times after the update was installed, want twice", got)
	}
}

// A CA loxilb would refuse takes the Ingress's rules down, as a missing Secret does, instead of
// leaving them with the CA they had.
func TestMtlsInvalidClientCARemovesRules(t *testing.T) {
	ctx := context.Background()
	pod := newTLSTestPod(t, append(mtlsSecrets(t), mtlsIngress(merged(frontendRequired)))...)
	c := pod.r.Client

	reconcileOK(t, pod.r, "web")
	updateSecret(t, c, frontendSecretName, map[string][]byte{"client-ca.crt": []byte("not a certificate")})

	_, err := pod.r.Reconcile(ctx, webReq)
	assertErrorContains(t, err, "client CA must hold PEM certificates only")
	if got := ruleCount(pod.loxilb); got != 0 {
		t.Fatalf("loxilb has %d rules, want none", got)
	}
	assertMark(t, getIngress(t, c), pod.markKey, "")
}

func TestMtlsBackendSecretUpdateRewritesFiles(t *testing.T) {
	pod := newTLSTestPod(t, append(mtlsSecrets(t), mtlsIngress(merged(backendVerify)))...)
	dir := pod.loxilb.certDir

	reconcileOK(t, pod.r, "web")

	newClientCert, newClientKey := testKeyPair(t, "loxilb-client-2")
	updateSecret(t, pod.r.Client, backendClientName, map[string][]byte{"tls.crt": newClientCert, "tls.key": newClientKey})

	reconcileOK(t, pod.r, "web")
	assertFile(t, backendFile(dir, "client.crt"), newClientCert, 0o644)
	assertFile(t, backendFile(dir, "client.key"), newClientKey, 0o600)
}

func TestMtlsFilesRemovedWithIngress(t *testing.T) {
	// The two share port 443, so they ask for the same client certificate setting.
	other := mtlsIngress(merged(frontendRequired, backendVerify))
	other.Name = "other"
	other.Spec.Rules[0].Host = "api.example.com"
	pod := newTLSTestPod(t, append(mtlsSecrets(t), mtlsIngress(merged(frontendRequired, backendVerify)), other)...)
	dir := pod.loxilb.certDir

	reconcileOK(t, pod.r, "web")
	reconcileOK(t, pod.r, "other")
	if _, err := os.Stat(backendFile(dir, "client.key")); err != nil {
		t.Fatalf("backend client key file: %v", err)
	}

	deleteIngress(t, pod.r.Client, "web")
	reconcileOK(t, pod.r, "web")

	assertNoPath(t, mtlsDir(dir, "web"))
	if _, err := os.Stat(filepath.Join(mtlsDir(dir, "other"), "backend", "client.key")); err != nil {
		t.Fatalf("the other Ingress's client key file is gone: %v", err)
	}
	rule := installedRule(t, pod.loxilb)
	if rule.Name != "default_other_https" {
		t.Fatalf("remaining rule is %s, want default_other_https", rule.Name)
	}
}
