package managers

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"

	loxiapi "github.com/loxilb-io/kube-loxilb/pkg/api"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// newCertStorePod is a Pod whose loxilb takes the client CA by certificate ID.
func newCertStorePod(t *testing.T, objs ...client.Object) (testPod, *record.FakeRecorder) {
	t.Helper()
	pod, recorder := newPortTestPod(t, objs...)
	pod.loxilb.certStore = true
	return pod, recorder
}

// storedClientCA returns the bundle loxilb holds under clientCACertID, or "" without one.
func storedClientCA(lb *fakeLoxilb) string {
	lb.mu.Lock()
	defer lb.mu.Unlock()
	return strings.TrimSpace(lb.certs[clientCACertID].CertPem)
}

func certCalls(lb *fakeLoxilb) (posts, puts, ruleCreates int) {
	lb.mu.Lock()
	defer lb.mu.Unlock()
	return lb.certPosts, lb.certPuts, lb.ruleCreates
}

// verifiedClientCAs returns, for every rule on port 443 that asks for client certificates, the CA
// loxilb verifies them against: the bundle the rule names, or the one it carries.
func verifiedClientCAs(t *testing.T, lb *fakeLoxilb) map[string]string {
	t.Helper()
	lb.mu.Lock()
	defer lb.mu.Unlock()
	out := map[string]string{}
	for _, rule := range lb.rules {
		fe := rule.Service.MtlsFrontend
		if rule.Service.Port != httpsPort || fe == nil {
			continue
		}
		if fe.ClientCaCertId != "" {
			out[rule.Service.Name] = strings.TrimSpace(lb.certs[fe.ClientCaCertId].CertPem)
			continue
		}
		ca, err := base64.StdEncoding.DecodeString(fe.ClientCaCertData)
		if err != nil {
			t.Fatal(err)
		}
		out[rule.Service.Name] = strings.TrimSpace(string(ca))
	}
	return out
}

// assertVerifiedWith checks that every rule on port 443 that asks for client certificates
// verifies them against ca.
func assertVerifiedWith(t *testing.T, lb *fakeLoxilb, ca []byte) {
	t.Helper()
	for rule, got := range verifiedClientCAs(t, lb) {
		if got != strings.TrimSpace(string(ca)) {
			t.Fatalf("rule %s verifies client certificates against another CA", rule)
		}
	}
}

// reconcileServes reconciles the Ingress and checks that nothing of it waits.
func reconcileServes(t *testing.T, r *LoxilbIngressReconciler, name string) {
	t.Helper()
	res, err := r.Reconcile(context.Background(), reqFor(name))
	if err != nil {
		t.Fatalf("reconcile %s: %v", name, err)
	}
	if res.RequeueAfter != resyncInterval {
		t.Fatalf("reconcile %s: RequeueAfter = %v, want %v", name, res.RequeueAfter, resyncInterval)
	}
}

func TestClientCAStoredOnceAndNamedByTheRules(t *testing.T) {
	pod, recorder := newCertStorePod(t,
		portIngress("a", "a.example.com", "/", 1000, false, requiredWith(frontendSecretName)),
		portIngress("b", "b.example.com", "/", 2000, false, requiredWith(frontendSecretName)))
	c := pod.r.Client
	ca := secretData(t, c, frontendSecretName, "client-ca.crt")

	reconcileServes(t, pod.r, "a")
	reconcileServes(t, pod.r, "b")

	assertHTTPSRules(t, pod.loxilb, "default_a_https a.example.com/ required", "default_b_https b.example.com/ required")
	pod.loxilb.mu.Lock()
	for _, rule := range pod.loxilb.rules {
		fe := rule.Service.MtlsFrontend
		if fe.ClientCaCertId != clientCACertID || fe.ClientCaCertData != "" {
			t.Errorf("rule %s has client_ca_cert_id %q and client_ca_cert_data %q, want only the ID", rule.Service.Name, fe.ClientCaCertId, fe.ClientCaCertData)
		}
	}
	if stored := pod.loxilb.certs[clientCACertID]; stored.Usage != loxiapi.CertUsageCA {
		t.Errorf("the client CA is stored with usage %q", stored.Usage)
	}
	pod.loxilb.mu.Unlock()
	if got := storedClientCA(pod.loxilb); got != strings.TrimSpace(string(ca)) {
		t.Fatalf("stored client CA = %q, want the CA of the Secret", got)
	}

	// Nothing changed: no certificate call and no rule is made again.
	reconcileServes(t, pod.r, "a")
	reconcileServes(t, pod.r, "b")
	if posts, puts, creates := certCalls(pod.loxilb); posts != 1 || puts != 0 || creates != 2 {
		t.Fatalf("certificate posts %d, puts %d, rule creates %d; want 1, 0, 2", posts, puts, creates)
	}
	for _, name := range []string{"a", "b"} {
		assertMark(t, ingressNamed(t, c, name), pod.markKey, "1")
	}
	assertEvents(t, recorder)
}

// A build without the capability gets the CA in the rule, and no certificate call.
func TestClientCAInTheRuleWithoutTheCapability(t *testing.T) {
	pod, _ := newPortTestPod(t, portIngress("a", "a.example.com", "/", 1000, false, requiredWith(frontendSecretName)))
	reconcileServes(t, pod.r, "a")

	rule := installedRule(t, pod.loxilb)
	if rule.MtlsFrontend.ClientCaCertId != "" || rule.MtlsFrontend.ClientCaCertData == "" {
		t.Fatalf("rule has client_ca_cert_id %q and client_ca_cert_data %q, want only the data", rule.MtlsFrontend.ClientCaCertId, rule.MtlsFrontend.ClientCaCertData)
	}
	if posts, puts, _ := certCalls(pod.loxilb); posts != 0 || puts != 0 {
		t.Fatalf("certificate posts %d, puts %d, want none", posts, puts)
	}
}

// A new CA in the Secret the Ingresses on the port share is one PUT: the rules stay, and nothing
// waits.
func TestSharedClientCAChangeIsOnePut(t *testing.T) {
	pod, recorder := newCertStorePod(t,
		portIngress("a", "a.example.com", "/", 1000, false, requiredWith(frontendSecretName)),
		portIngress("b", "b.example.com", "/", 2000, false, requiredWith(frontendSecretName)),
		portIngress("c", "c.example.com", "/", 3000, false, requiredWith(frontendSecretName)))
	c := pod.r.Client
	for _, name := range []string{"a", "b", "c"} {
		reconcileServes(t, pod.r, name)
	}

	newCA, _ := testKeyPair(t, "client-ca-new")
	updateSecret(t, c, frontendSecretName, map[string][]byte{"client-ca.crt": newCA})

	// The Ingress reconciled first replaces the CA, whichever it is.
	reconcileServes(t, pod.r, "b")
	assertVerifiedWith(t, pod.loxilb, newCA)
	reconcileServes(t, pod.r, "a")
	reconcileServes(t, pod.r, "c")

	assertHTTPSRules(t, pod.loxilb, "default_a_https a.example.com/ required", "default_b_https b.example.com/ required", "default_c_https c.example.com/ required")
	if posts, puts, creates := certCalls(pod.loxilb); posts != 1 || puts != 1 || creates != 3 {
		t.Fatalf("certificate posts %d, puts %d, rule creates %d; want 1, 1, 3", posts, puts, creates)
	}
	for _, name := range []string{"a", "b", "c"} {
		assertMark(t, ingressNamed(t, c, name), pod.markKey, "1")
	}
	assertEvents(t, recorder)
}

// When the Ingress the port follows gets a new CA that another Ingress on the port doesn't have,
// the stored CA is replaced only once the rules of that Ingress are gone.
func TestClientCAReplacedOnceIngressesWithTheOldOneAreGone(t *testing.T) {
	pod, recorder := newCertStorePod(t,
		portIngress("owner", "owner.example.com", "/", 1000, false, requiredWith(frontendSecretName)),
		portIngress("copy", "copy.example.com", "/", 2000, false, requiredWith("client-ca-copy")))
	c := pod.r.Client
	oldCA := secretData(t, c, frontendSecretName, "client-ca.crt")
	if err := c.Create(context.Background(), opaqueSecret("client-ca-copy", map[string][]byte{"client-ca.crt": oldCA})); err != nil {
		t.Fatal(err)
	}
	reconcileServes(t, pod.r, "owner")
	reconcileServes(t, pod.r, "copy")
	assertHTTPSRules(t, pod.loxilb, "default_copy_https copy.example.com/ required", "default_owner_https owner.example.com/ required")

	newCA, _ := testKeyPair(t, "client-ca-new")
	updateSecret(t, c, frontendSecretName, map[string][]byte{"client-ca.crt": newCA})

	// The owner waits, and its rule doesn't stay with the old CA meanwhile.
	reconcileWaits(t, pod.r, "owner")
	assertHTTPSRules(t, pod.loxilb, "default_copy_https copy.example.com/ required")
	assertVerifiedWith(t, pod.loxilb, oldCA)
	assertMark(t, ingressNamed(t, c, "owner"), pod.markKey, "")

	reconcileOK(t, pod.r, "copy")
	assertHTTPSRules(t, pod.loxilb)
	assertEvents(t, recorder, "older Ingress default/owner, and this Ingress has a different client CA")

	reconcileServes(t, pod.r, "owner")
	assertHTTPSRules(t, pod.loxilb, "default_owner_https owner.example.com/ required")
	assertVerifiedWith(t, pod.loxilb, newCA)
	assertMark(t, ingressNamed(t, c, "owner"), pod.markKey, "1")
	if _, puts, _ := certCalls(pod.loxilb); puts != 1 {
		t.Fatalf("certificate puts = %d, want 1", puts)
	}
}

// A mode change still empties the port first, also with the CA in the store.
func TestModeChangeWaitsWithTheClientCAInTheStore(t *testing.T) {
	ctx := context.Background()
	pod, _ := newCertStorePod(t,
		portIngress("first", tlsHost, "/a", 1000, true, requiredWith(frontendSecretName)),
		portIngress("second", tlsHost, "/b", 2000, true, requiredWith(frontendSecretName)))
	c := pod.r.Client
	reconcileServes(t, pod.r, "first")
	reconcileServes(t, pod.r, "second")

	first := ingressNamed(t, c, "first")
	first.Annotations = map[string]string{mtlsFrontendModeAnnotation: "optional", mtlsFrontendSecretAnnotation: frontendSecretName}
	if err := c.Update(ctx, first); err != nil {
		t.Fatal(err)
	}

	reconcileWaits(t, pod.r, "first")
	assertHTTPSRules(t, pod.loxilb, "default_second_https www.example.com/b required")
	reconcileOK(t, pod.r, "second")
	reconcileServes(t, pod.r, "first")
	assertHTTPSRules(t, pod.loxilb, "default_first_https www.example.com/a optional")
}

// A CA stored before, which no rule names, is replaced right away.
func TestLeftoverClientCAIsReplaced(t *testing.T) {
	pod, _ := newCertStorePod(t, portIngress("a", "a.example.com", "/", 1000, false, requiredWith(frontendSecretName)))
	leftover, _ := testKeyPair(t, "leftover")
	pod.loxilb.certs = map[string]loxiapi.Cert{
		clientCACertID: {CertId: clientCACertID, Usage: loxiapi.CertUsageCA, CertPem: string(leftover)},
	}

	reconcileServes(t, pod.r, "a")
	assertVerifiedWith(t, pod.loxilb, secretData(t, pod.r.Client, frontendSecretName, "client-ca.crt"))
	if posts, puts, _ := certCalls(pod.loxilb); posts != 0 || puts != 1 {
		t.Fatalf("certificate posts %d, puts %d, want 0, 1", posts, puts)
	}
}

// When loxilb doesn't confirm a new CA, the rules that name it go, so that no listener keeps the
// previous one, and come back from the stored CA.
func TestUnconfirmedClientCARemovesTheRulesThatUseIt(t *testing.T) {
	pod, recorder := newCertStorePod(t,
		portIngress("a", "a.example.com", "/", 1000, false, requiredWith(frontendSecretName)),
		portIngress("b", "b.example.com", "/", 2000, false, requiredWith(frontendSecretName)))
	c := pod.r.Client
	reconcileServes(t, pod.r, "a")
	reconcileServes(t, pod.r, "b")

	newCA, _ := testKeyPair(t, "client-ca-new")
	updateSecret(t, c, frontendSecretName, map[string][]byte{"client-ca.crt": newCA})
	pod.loxilb.mu.Lock()
	pod.loxilb.certPutFails = true
	pod.loxilb.mu.Unlock()

	if _, err := pod.r.Reconcile(context.Background(), reqFor("a")); err == nil {
		t.Fatal("reconcile a: want an error for the unconfirmed CA")
	}
	assertHTTPSRules(t, pod.loxilb)
	assertMark(t, ingressNamed(t, c, "a"), pod.markKey, "")
	assertMark(t, ingressNamed(t, c, "b"), pod.markKey, "")
	assertEvents(t, recorder, "loxilb didn't confirm the new client CA of port 443, so the 2 rule(s) that use it were removed")

	pod.loxilb.mu.Lock()
	pod.loxilb.certPutFails = false
	pod.loxilb.mu.Unlock()
	reconcileServes(t, pod.r, "a")
	reconcileServes(t, pod.r, "b")
	assertHTTPSRules(t, pod.loxilb, "default_a_https a.example.com/ required", "default_b_https b.example.com/ required")
	assertVerifiedWith(t, pod.loxilb, newCA)
	if _, puts, _ := certCalls(pod.loxilb); puts != 1 {
		t.Fatalf("certificate puts = %d, want 1: the stored CA is already the new one", puts)
	}
}

// An Ingress with backend verification doesn't decide the client CA of the port, and its rules,
// which loxilb refuses, don't name the stored one. Reconciled while loxilb has no stored CA, it
// stores none.
func TestBackendVerifyIngressLeavesTheStoredClientCA(t *testing.T) {
	// The backend Secrets only: the port Secrets have the client CA.
	pod, _ := newCertStorePod(t, append(mtlsSecrets(t)[1:],
		portIngress("backend", "backend.example.com", "/", 2000, false, merged(frontendRequired, backendVerify)))...)
	_, _ = pod.r.Reconcile(context.Background(), reqFor("backend"))

	if posts, puts, _ := certCalls(pod.loxilb); posts != 0 || puts != 0 {
		t.Fatalf("certificate posts %d, puts %d, want none", posts, puts)
	}
	pod.loxilb.mu.Lock()
	defer pod.loxilb.mu.Unlock()
	for _, rule := range pod.loxilb.rules {
		if namesClientCA(rule.Service) {
			t.Fatalf("rule %s names the stored client CA", rule.Service.Name)
		}
	}
}

func TestRuleIngress(t *testing.T) {
	tests := []struct {
		rule string
		want types.NamespacedName
		ok   bool
	}{
		{rule: "default_web_https", want: types.NamespacedName{Namespace: "default", Name: "web"}, ok: true},
		{rule: "team-a_web.v2", want: types.NamespacedName{Namespace: "team-a", Name: "web.v2"}, ok: true},
		{rule: "web"},
		{rule: "_web_https"},
		{rule: "default__https"},
		{rule: "default_a_b"},
	}
	for _, tt := range tests {
		got, ok := ruleIngress(tt.rule)
		if ok != tt.ok || got != tt.want {
			t.Errorf("ruleIngress(%q) = %v, %v; want %v, %v", tt.rule, got, ok, tt.want, tt.ok)
		}
	}
}
