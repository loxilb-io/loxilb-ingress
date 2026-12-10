package managers

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	loxiapi "github.com/loxilb-io/kube-loxilb/pkg/api"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"loxilb.io/loxilb-ingress-manager/pkg"
)

const otherCASecret = "client-ca-2"

// portIngress is an Ingress of the web Service for host and path, created at the given second.
// With tls the host is in spec.tls with the Secret "tls".
func portIngress(name, host, path string, created int64, tls bool, annotations map[string]string) *netv1.Ingress {
	ing := testIngress(path, 1)
	ing.Name = name
	ing.CreationTimestamp = metav1.NewTime(time.Unix(created, 0))
	ing.Spec.Rules[0].Host = host
	if tls {
		ing.Spec.TLS = []netv1.IngressTLS{{Hosts: []string{host}, SecretName: "tls"}}
	}
	ing.Annotations = annotations
	return ing
}

// requiredWith asks for client certificates checked against the CA in the Secret.
func requiredWith(secret string) map[string]string {
	return map[string]string{mtlsFrontendModeAnnotation: "required", mtlsFrontendSecretAnnotation: secret}
}

// portSecrets are the TLS Secret "tls" and two client CAs in two Secrets.
func portSecrets(t *testing.T) []client.Object {
	t.Helper()
	certPEM, keyPEM := testKeyPair(t, "tls")
	ca, _ := testKeyPair(t, "client-ca")
	otherCA, _ := testKeyPair(t, "client-ca-2")
	return []client.Object{
		tlsSecret("tls", certPEM, keyPEM),
		opaqueSecret(frontendSecretName, map[string][]byte{"client-ca.crt": ca}),
		opaqueSecret(otherCASecret, map[string][]byte{"client-ca.crt": otherCA}),
	}
}

func newPortTestPod(t *testing.T, objs ...client.Object) (testPod, *record.FakeRecorder) {
	t.Helper()
	pod := newTLSTestPod(t, append(portSecrets(t), objs...)...)
	recorder := record.NewFakeRecorder(100)
	pod.r.Recorder = recorder
	return pod, recorder
}

// httpsRules returns "name host path mode" of every rule on port 443, sorted. mode is the client
// certificate mode, or "-".
func httpsRules(lb *fakeLoxilb) []string {
	lb.mu.Lock()
	defer lb.mu.Unlock()
	out := []string{}
	for _, rule := range lb.rules {
		if rule.Service.Port != httpsPort {
			continue
		}
		mode := "-"
		if fe := rule.Service.MtlsFrontend; fe != nil && fe.ClientCertMode != nil {
			mode = *fe.ClientCertMode
		}
		out = append(out, fmt.Sprintf("%s %s%s %s", rule.Service.Name, rule.Service.Host, rule.Service.PathPrefix, mode))
	}
	sort.Strings(out)
	return out
}

func assertHTTPSRules(t *testing.T, lb *fakeLoxilb, want ...string) {
	t.Helper()
	if got := httpsRules(lb); strings.Join(got, "; ") != strings.Join(want, "; ") {
		t.Fatalf("rules on port 443 = %v, want %v", got, want)
	}
}

// clientCAs returns the client CA of every rule on port 443, decoded.
func clientCAs(t *testing.T, lb *fakeLoxilb) []string {
	t.Helper()
	lb.mu.Lock()
	defer lb.mu.Unlock()
	out := []string{}
	for _, rule := range lb.rules {
		if rule.Service.Port != httpsPort || rule.Service.MtlsFrontend == nil {
			continue
		}
		ca, err := base64.StdEncoding.DecodeString(rule.Service.MtlsFrontend.ClientCaCertData)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(ca))
	}
	return out
}

func assertEvents(t *testing.T, recorder *record.FakeRecorder, want ...string) {
	t.Helper()
	got := drainEvents(recorder)
	if len(got) != len(want) {
		t.Fatalf("events = %q, want %d containing %q", got, len(want), want)
	}
	for i := range want {
		if !strings.Contains(got[i], want[i]) {
			t.Fatalf("event %q, want one containing %q", got[i], want[i])
		}
	}
}

func reconcileWaits(t *testing.T, r *LoxilbIngressReconciler, name string) {
	t.Helper()
	res, err := r.Reconcile(context.Background(), reqFor(name))
	if err != nil {
		t.Fatalf("reconcile %s: %v", name, err)
	}
	if res.RequeueAfter != backendRetryInterval {
		t.Fatalf("reconcile %s: RequeueAfter = %v, want %v", name, res.RequeueAfter, backendRetryInterval)
	}
}

func TestClientCertPolicyOf(t *testing.T) {
	ca, _ := testKeyPair(t, "client-ca")
	data := base64.StdEncoding.EncodeToString(ca)
	// The same CA, with spaces around the PEM and the base64 text broken into lines.
	spaced := base64.StdEncoding.EncodeToString(append(append([]byte("\n "), ca...), "\n\n"...))
	var wrapped strings.Builder
	for i := 0; i < len(spaced); i += 64 {
		wrapped.WriteString(spaced[i:min(i+64, len(spaced))] + "\n")
	}
	crlf := bytes.ReplaceAll(ca, []byte("\n"), []byte("\r\n"))
	mode := func(m string) *string { return &m }

	none := clientCertPolicy{}
	required := clientCertPolicy{mode: "required", ca: "bundle " + strings.TrimSpace(string(ca))}
	tests := []struct {
		name     string
		frontend *loxiapi.MtlsFrontend
		want     clientCertPolicy
	}{
		{name: "none", want: none},
		{name: "no mode", frontend: &loxiapi.MtlsFrontend{ClientCaCertData: data}, want: none},
		{name: "disabled", frontend: &loxiapi.MtlsFrontend{ClientCertMode: mode("disabled"), ClientCaCertData: data}, want: none},
		{name: "required", frontend: &loxiapi.MtlsFrontend{ClientCertMode: mode("required"), ClientCaCertData: data}, want: required},
		{name: "same CA otherwise encoded", frontend: &loxiapi.MtlsFrontend{ClientCertMode: mode("required"), ClientCaCertData: wrapped.String()}, want: required},
		{
			// loxilb compares the bytes, not the certificates.
			name:     "same CA with CRLF line ends",
			frontend: &loxiapi.MtlsFrontend{ClientCertMode: mode("required"), ClientCaCertData: base64.StdEncoding.EncodeToString(crlf)},
			want:     clientCertPolicy{mode: "required", ca: "bundle " + strings.TrimSpace(string(crlf))},
		},
		{
			// GET lists require_client_cn false for a rule posted without it.
			name:     "CN pattern without the CN check",
			frontend: &loxiapi.MtlsFrontend{ClientCertMode: mode("required"), ClientCaCertData: data, RequireClientCn: boolPtr(false), ClientCnPattern: "*.corp"},
			want:     required,
		},
		{
			name:     "CN check",
			frontend: &loxiapi.MtlsFrontend{ClientCertMode: mode("required"), ClientCaCertData: data, RequireClientCn: boolPtr(true), ClientCnPattern: "*.corp"},
			want:     clientCertPolicy{mode: "required", ca: required.ca, requireCN: true, cnPattern: "*.corp"},
		},
		{
			// loxilb compares the ID, whatever it holds.
			name:     "CA ID",
			frontend: frontendByCertID(&loxiapi.MtlsFrontend{ClientCertMode: mode("required"), ClientCaCertData: data}),
			want:     clientCertPolicy{mode: "required", ca: "cert " + clientCACertID},
		},
		{
			name:     "CA file",
			frontend: &loxiapi.MtlsFrontend{ClientCertMode: mode("optional"), ClientCaPath: "/opt/ca.crt", ClientCaCertData: data},
			want:     clientCertPolicy{mode: "optional", ca: "file /opt/ca.crt"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := clientCertPolicyOf(tt.frontend); got != tt.want {
				t.Fatalf("clientCertPolicyOf = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestClientCertPolicyDifferences(t *testing.T) {
	required := clientCertPolicy{mode: "required", ca: "bundle A"}
	tests := []struct {
		name string
		a, b clientCertPolicy
		want string
	}{
		{name: "same", a: required, b: required},
		{name: "none and required", a: clientCertPolicy{}, b: required, want: "mode"},
		{name: "mode and CA", a: required, b: clientCertPolicy{mode: "optional", ca: "bundle B"}, want: "mode, client CA"},
		{name: "CA and CN check", a: required, b: clientCertPolicy{mode: "required", ca: "bundle B", requireCN: true, cnPattern: "x"}, want: "client CA, CN check"},
		{name: "CN pattern", a: clientCertPolicy{mode: "required", ca: "bundle A", requireCN: true, cnPattern: "x"}, b: clientCertPolicy{mode: "required", ca: "bundle A", requireCN: true, cnPattern: "y"}, want: "CN check"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := strings.Join(tt.a.differences(tt.b), ", "); got != tt.want {
				t.Fatalf("differences = %q, want %q", got, tt.want)
			}
		})
	}
}

// Whatever order a Pod reconciles them in, port 443 follows the older Ingress, and the newer one
// with another setting leaves out its HTTPS path.
func TestPortFollowsOldestIngressClientCert(t *testing.T) {
	ctx := context.Background()
	secure := portIngress("secure", "secure.example.com", "/", 1000, false, requiredWith(frontendSecretName))
	plain := portIngress("plain", tlsHost, "/", 2000, true, nil)
	pods := newTestPods(t, []string{"loxilb-ingress-aaaaa", "loxilb-ingress-bbbbb"}, append(append(webBackend(), portSecrets(t)...), secure, plain)...)
	orders := [][]string{{"plain", "secure"}, {"secure", "plain"}}

	for i, pod := range pods {
		recorder := record.NewFakeRecorder(100)
		pod.r.Recorder = recorder
		for _, name := range orders[i] {
			if _, err := pod.r.Reconcile(ctx, reqFor(name)); err != nil {
				t.Fatalf("pod %d: reconcile %s: %v", i, name, err)
			}
		}
		assertHTTPSRules(t, pod.loxilb, "default_secure_https secure.example.com/ required")
		assertEvents(t, recorder, "Warning ClientCertConflict 1 HTTPS path(s) not installed: the Ingresses on port 443 share the client certificate setting of the older Ingress default/secure, and this Ingress has a different mode")
	}
	for _, pod := range pods {
		assertMark(t, ingressNamed(t, pod.r.Client, "secure"), pod.markKey, "1")
		assertMark(t, ingressNamed(t, pod.r.Client, "plain"), pod.markKey, "")
	}
}

func TestIngressesWithTheSameClientCertSharePort(t *testing.T) {
	pod, recorder := newPortTestPod(t,
		portIngress("a", "a.example.com", "/", 1000, false, requiredWith(frontendSecretName)),
		portIngress("b", "b.example.com", "/", 2000, false, requiredWith(frontendSecretName)))

	reconcileOK(t, pod.r, "b")
	reconcileOK(t, pod.r, "a")
	assertHTTPSRules(t, pod.loxilb, "default_a_https a.example.com/ required", "default_b_https b.example.com/ required")
	assertEvents(t, recorder)
	assertMark(t, ingressNamed(t, pod.r.Client, "b"), pod.markKey, "1")
}

// The same bundle in another Secret is the same setting; another CA isn't.
func TestClientCAIsComparedByContent(t *testing.T) {
	ctx := context.Background()
	pod, recorder := newPortTestPod(t,
		portIngress("a", "a.example.com", "/", 1000, false, requiredWith(frontendSecretName)),
		portIngress("b", "b.example.com", "/", 2000, false, requiredWith(otherCASecret)))
	c := pod.r.Client

	reconcileOK(t, pod.r, "a")
	reconcileOK(t, pod.r, "b")
	assertHTTPSRules(t, pod.loxilb, "default_a_https a.example.com/ required")
	assertEvents(t, recorder, "this Ingress has a different client CA")

	// The CA of a, with a line break in front.
	ca := append([]byte("\n"), secretData(t, c, frontendSecretName, "client-ca.crt")...)
	if err := c.Create(ctx, opaqueSecret("copy", map[string][]byte{"client-ca.crt": ca})); err != nil {
		t.Fatal(err)
	}
	b := ingressNamed(t, c, "b")
	b.Annotations[mtlsFrontendSecretAnnotation] = "copy"
	if err := c.Update(ctx, b); err != nil {
		t.Fatal(err)
	}
	reconcileOK(t, pod.r, "b")
	assertHTTPSRules(t, pod.loxilb, "default_a_https a.example.com/ required", "default_b_https b.example.com/ required")
	assertEvents(t, recorder)
}

func TestHTTPPathsStayWhenHTTPSPathsAreLeftOut(t *testing.T) {
	plain := portIngress("plain", tlsHost, "/", 2000, true, nil)
	plain.Spec.Rules = append(plain.Spec.Rules, *plain.Spec.Rules[0].DeepCopy())
	plain.Spec.Rules[1].Host = "http.example.com"
	pod, recorder := newPortTestPod(t, portIngress("secure", "secure.example.com", "/", 1000, false, requiredWith(frontendSecretName)), plain)

	reconcileOK(t, pod.r, "plain")
	assertHTTPSRules(t, pod.loxilb)
	assertRules(t, pod.loxilb, "default_plain / -> 10.1.0.1:8000")
	assertEvents(t, recorder, "1 HTTPS path(s) not installed")
	assertMark(t, ingressNamed(t, pod.r.Client, "plain"), pod.markKey, "")
}

// When the Ingress the port follows asks for another setting, it waits until the rules with the
// old one are gone: those of the other Ingresses, which no longer agree, and its own.
func TestPortSettingChangeWaitsForRulesWithTheOldOne(t *testing.T) {
	ctx := context.Background()
	pod, recorder := newPortTestPod(t,
		portIngress("first", tlsHost, "/a", 1000, true, nil),
		portIngress("second", tlsHost, "/b", 2000, true, nil))
	c := pod.r.Client

	reconcileOK(t, pod.r, "first")
	reconcileOK(t, pod.r, "second")
	assertHTTPSRules(t, pod.loxilb, "default_first_https www.example.com/a -", "default_second_https www.example.com/b -")

	first := ingressNamed(t, c, "first")
	first.Annotations = requiredWith(frontendSecretName)
	if err := c.Update(ctx, first); err != nil {
		t.Fatal(err)
	}

	reconcileWaits(t, pod.r, "first")
	assertHTTPSRules(t, pod.loxilb, "default_second_https www.example.com/b -")
	assertMark(t, ingressNamed(t, c, "first"), pod.markKey, "")

	reconcileOK(t, pod.r, "second")
	assertHTTPSRules(t, pod.loxilb)
	assertEvents(t, recorder, "older Ingress default/first, and this Ingress has a different mode")
	assertMark(t, ingressNamed(t, c, "second"), pod.markKey, "")

	reconcileOK(t, pod.r, "first")
	assertHTTPSRules(t, pod.loxilb, "default_first_https www.example.com/a required")
	assertMark(t, ingressNamed(t, c, "first"), pod.markKey, "1")
}

// A new client CA in a Secret that the Ingresses on the port share goes to all of them: each
// removes its rule until the last one has been reconciled, and the others are retried.
func TestSharedClientCAChangeReachesEveryIngress(t *testing.T) {
	pod, recorder := newPortTestPod(t,
		portIngress("a", "a.example.com", "/", 1000, false, requiredWith(frontendSecretName)),
		portIngress("b", "b.example.com", "/", 2000, false, requiredWith(frontendSecretName)),
		portIngress("c", "c.example.com", "/", 3000, false, requiredWith(frontendSecretName)))
	c := pod.r.Client
	for _, name := range []string{"a", "b", "c"} {
		reconcileOK(t, pod.r, name)
	}

	newCA, _ := testKeyPair(t, "client-ca-new")
	updateSecret(t, c, frontendSecretName, map[string][]byte{"client-ca.crt": newCA})

	reconcileWaits(t, pod.r, "b")
	reconcileWaits(t, pod.r, "a")
	reconcileOK(t, pod.r, "c")
	assertHTTPSRules(t, pod.loxilb, "default_c_https c.example.com/ required")
	reconcileOK(t, pod.r, "a")
	reconcileOK(t, pod.r, "b")

	assertHTTPSRules(t, pod.loxilb, "default_a_https a.example.com/ required", "default_b_https b.example.com/ required", "default_c_https c.example.com/ required")
	for _, ca := range clientCAs(t, pod.loxilb) {
		if ca != string(newCA) {
			t.Fatalf("a rule has the client CA %q, want the new one", ca)
		}
	}
	for _, name := range []string{"a", "b", "c"} {
		assertMark(t, ingressNamed(t, c, name), pod.markKey, "1")
	}
	assertEvents(t, recorder)
}

func TestNextIngressDecidesWhenTheOwnerIsDeleted(t *testing.T) {
	pod, recorder := newPortTestPod(t,
		portIngress("secure", "secure.example.com", "/", 1000, false, requiredWith(frontendSecretName)),
		portIngress("plain", tlsHost, "/", 2000, true, nil))

	reconcileOK(t, pod.r, "secure")
	reconcileOK(t, pod.r, "plain")
	assertHTTPSRules(t, pod.loxilb, "default_secure_https secure.example.com/ required")
	drainEvents(recorder)

	deleteIngress(t, pod.r.Client, "secure")
	reconcileOK(t, pod.r, "secure")
	reconcileOK(t, pod.r, "plain")
	assertHTTPSRules(t, pod.loxilb, "default_plain_https www.example.com/ -")
	assertMark(t, ingressNamed(t, pod.r.Client, "plain"), pod.markKey, "1")
	assertEvents(t, recorder)
}

// Only an Ingress whose HTTPS rules can be installed decides the setting of the port.
func TestPortClientCertSkipsIngressesThatInstallNothing(t *testing.T) {
	direct := portIngress("direct", "direct.example.com", "/", 100, true, map[string]string{pkg.DirectLBServiceAnnotation: "tcp"})
	other := portIngress("other-class", "other.example.com", "/", 200, true, nil)
	nginx := "nginx"
	other.Spec.IngressClassName = &nginx
	backend := portIngress("backend", "backend.example.com", "/", 300, false, backendVerify)
	noSecret := portIngress("no-secret", "nosecret.example.com", "/", 400, false, requiredWith("missing"))
	http := portIngress("http", "http.example.com", "/", 500, false, nil)
	secure := portIngress("secure", "secure.example.com", "/", 600, false, requiredWith(frontendSecretName))
	plain := portIngress("plain", tlsHost, "/", 700, true, nil)
	r := newTestReconciler(t, append(portSecrets(t), direct, other, backend, noSecret, http, secure, plain)...)

	port, err := r.portClientCert(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if port == nil || port.owner.Name != "secure" || port.policy.mode != "required" {
		t.Fatalf("port 443 follows %+v, want the setting of default/secure", port)
	}
}

func TestIngressesSharingPortClientCert(t *testing.T) {
	gone := portIngress("gone", "gone.example.com", "/", 500, true, nil)
	secure := portIngress("secure", "secure.example.com", "/", 1000, false, requiredWith(frontendSecretName))
	plain := portIngress("plain", tlsHost, "/", 2000, true, nil)
	http := portIngress("http", "http.example.com", "/", 3000, false, nil)
	newer := portIngress("newer", "newer.example.com", "/", 4000, false, requiredWith(otherCASecret))
	r := newTestReconciler(t, append(portSecrets(t), secure, plain, http, newer)...)
	ctx := context.Background()

	names := func(requests []reconcile.Request) string {
		out := []string{}
		for _, req := range requests {
			out = append(out, req.Name)
		}
		sort.Strings(out)
		return strings.Join(out, ",")
	}
	tests := []struct {
		changed *netv1.Ingress
		want    string
	}{
		{changed: secure, want: "newer,plain"},
		// The setting of a newer Ingress decides nothing.
		{changed: plain},
		{changed: newer},
		{changed: http},
		// An older Ingress that is gone may have been the one the port followed.
		{changed: gone, want: "newer,plain,secure"},
	}
	for _, tt := range tests {
		t.Run(tt.changed.Name, func(t *testing.T) {
			if got := names(r.ingressesSharingPortClientCert(ctx, tt.changed)); got != tt.want {
				t.Fatalf("requests = %q, want %q", got, tt.want)
			}
		})
	}

	secrets := []struct {
		name string
		want string
	}{
		{name: frontendSecretName, want: "newer,plain,secure"},
		{name: otherCASecret},
		{name: "tls"},
	}
	for _, tt := range secrets {
		t.Run("secret "+tt.name, func(t *testing.T) {
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: testNs, Name: tt.name}}
			if got := names(r.ingressesSharingPortClientCertOfSecret(ctx, secret)); got != tt.want {
				t.Fatalf("requests = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSplitClientCertsInUse(t *testing.T) {
	mode := "required"
	required := &loxiapi.MtlsFrontend{ClientCertMode: &mode, ClientCaCertData: base64.StdEncoding.EncodeToString([]byte("CA"))}
	rule := func(name, ip string, port uint16, frontend *loxiapi.MtlsFrontend) loxiapi.LoadBalancerModel {
		return loxiapi.LoadBalancerModel{Service: loxiapi.LoadBalancerService{
			Name: name, ExternalIP: ip, Port: port, Protocol: "tcp", Host: name + ".example.com", PathPrefix: "/", MtlsFrontend: frontend,
		}}
	}
	own := map[string]struct{}{"default_web_https": {}}
	models := []loxiapi.LoadBalancerModel{
		rule("default_web_https", "10.0.0.1", 443, required),
		rule("default_web_https", "10.0.0.1", 443, required),
		rule("default_web", "10.0.0.1", 80, nil),
	}

	tests := []struct {
		name      string
		installed []loxiapi.LoadBalancerModel
		ready     int
		waiting   string
	}{
		{name: "own rule", installed: []loxiapi.LoadBalancerModel{rule("default_web_https", "10.0.0.1", 443, nil)}, ready: 3},
		{name: "same setting", installed: []loxiapi.LoadBalancerModel{rule("default_a_https", "10.0.0.1", 443, required)}, ready: 3},
		{name: "other address", installed: []loxiapi.LoadBalancerModel{rule("default_a_https", "0.0.0.0", 443, nil)}, ready: 3},
		{name: "other port", installed: []loxiapi.LoadBalancerModel{rule("default_a", "10.0.0.1", 8443, nil)}, ready: 3},
		{
			name:      "other setting",
			installed: []loxiapi.LoadBalancerModel{rule("default_a_https", "10.0.0.1", 443, nil)},
			ready:     1,
			waiting:   "2 path(s) on port 443 wait for the rule default_a_https to be removed, which has another client certificate setting",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ready, waiting := splitClientCertsInUse(tt.installed, own, models)
			if len(ready) != tt.ready {
				t.Fatalf("%d rules ready, want %d", len(ready), tt.ready)
			}
			got := ""
			if len(waiting) == 1 {
				got = waiting[0].Error()
			} else if len(waiting) > 1 {
				t.Fatalf("waiting = %v, want one error", waiting)
			}
			if got != tt.waiting {
				t.Fatalf("waiting = %q, want %q", got, tt.waiting)
			}
		})
	}
}
