package managers

import (
	"bytes"
	"context"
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

func frontendCAPath(certDir string) string {
	return filepath.Join(mtlsDir(certDir, "web"), "frontend", "client-ca.crt")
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
	ca, _ := testKeyPair(t, "client-ca")
	serverCert, _ := testKeyPair(t, "server")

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
		{name: "required", annotations: required(nil), secret: caSecret, wantMode: "required", wantCA: ca},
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
			// loxilb reads the CA from the file; the data field stays empty.
			if got.ClientCaPath != frontendCAPath(dir) {
				t.Errorf("client_ca_path = %q, want %q", got.ClientCaPath, frontendCAPath(dir))
			}
			if got.ClientCaCertData != "" {
				t.Errorf("client_ca_cert_data is set, want only the path")
			}
			assertFile(t, got.ClientCaPath, tt.wantCA, 0o644)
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
			ClientCertMode:  &mode,
			ClientCaPath:    "/opt/loxilb/cert/client/default/web/frontend/client-ca.crt",
			RequireClientCn: boolPtr(true),
			ClientCnPattern: "*.corp.example.com",
		}
	}
	with := func(change func(*loxiapi.MtlsFrontend)) *loxiapi.MtlsFrontend {
		m := base()
		change(m)
		return m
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
		{"CA path", base(), with(func(m *loxiapi.MtlsFrontend) { m.ClientCaPath = "/other/client-ca.crt" }), true},
		{"CN check off", base(), with(func(m *loxiapi.MtlsFrontend) { m.RequireClientCn = boolPtr(false) }), true},
		{"CN check unset", base(), with(func(m *loxiapi.MtlsFrontend) { m.RequireClientCn = nil }), true},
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
			if rule.MtlsFrontend != nil && rule.MtlsFrontend.ClientCaPath != frontendCAPath(pod.loxilb.certDir) {
				t.Errorf("client_ca_path = %q, want %q", rule.MtlsFrontend.ClientCaPath, frontendCAPath(pod.loxilb.certDir))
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

func TestMtlsSecretUpdateRewritesFiles(t *testing.T) {
	ctx := context.Background()
	pod := newTLSTestPod(t, append(mtlsSecrets(t), mtlsIngress(merged(frontendRequired, backendVerify)))...)
	c := pod.r.Client
	dir := pod.loxilb.certDir

	reconcileOK(t, pod.r, "web")

	newCA, _ := testKeyPair(t, "client-ca-2")
	newClientCert, newClientKey := testKeyPair(t, "loxilb-client-2")
	updates := map[string]map[string][]byte{
		frontendSecretName: {"client-ca.crt": newCA},
		backendClientName:  {"tls.crt": newClientCert, "tls.key": newClientKey},
	}
	for name, data := range updates {
		secret := &corev1.Secret{}
		if err := c.Get(ctx, reqFor(name).NamespacedName, secret); err != nil {
			t.Fatal(err)
		}
		secret.Data = data
		if err := c.Update(ctx, secret); err != nil {
			t.Fatal(err)
		}
	}

	reconcileOK(t, pod.r, "web")
	assertFile(t, frontendCAPath(dir), newCA, 0o644)
	assertFile(t, backendFile(dir, "client.crt"), newClientCert, 0o644)
	assertFile(t, backendFile(dir, "client.key"), newClientKey, 0o600)
}

func TestMtlsFilesRemovedWithIngress(t *testing.T) {
	other := mtlsIngress(merged(frontendRequired))
	other.Name = "other"
	other.Spec.Rules[0].Host = "api.example.com"
	pod := newTLSTestPod(t, append(mtlsSecrets(t), mtlsIngress(merged(frontendRequired, backendVerify)), other)...)
	dir := pod.loxilb.certDir

	reconcileOK(t, pod.r, "web")
	reconcileOK(t, pod.r, "other")
	if _, err := os.Stat(frontendCAPath(dir)); err != nil {
		t.Fatalf("frontend CA file: %v", err)
	}
	if _, err := os.Stat(backendFile(dir, "client.key")); err != nil {
		t.Fatalf("backend client key file: %v", err)
	}

	deleteIngress(t, pod.r.Client, "web")
	reconcileOK(t, pod.r, "web")

	assertNoPath(t, mtlsDir(dir, "web"))
	if _, err := os.Stat(filepath.Join(mtlsDir(dir, "other"), "frontend", "client-ca.crt")); err != nil {
		t.Fatalf("the other Ingress's CA file is gone: %v", err)
	}
	rule := installedRule(t, pod.loxilb)
	if rule.Name != "default_other_https" {
		t.Fatalf("remaining rule is %s, want default_other_https", rule.Name)
	}
}
