package managers

import (
	"context"
	"testing"

	loxiapi "github.com/loxilb-io/kube-loxilb/pkg/api"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"loxilb.io/loxilb-ingress-manager/pkg"
)

// forwardedForIngress is the web Ingress with an HTTP host and an HTTPS host, and the given
// loxilb.io/forwarded-for value; "" leaves the annotation out.
func forwardedForIngress(value string) *netv1.Ingress {
	ing := testIngress("/", 1)
	secure := *ing.Spec.Rules[0].DeepCopy()
	secure.Host = "secure.example.com"
	ing.Spec.Rules = append(ing.Spec.Rules, secure)
	ing.Spec.TLS = []netv1.IngressTLS{{Hosts: []string{secure.Host}}}
	if value != "" {
		ing.Annotations = map[string]string{pkg.ForwardedForAnnotation: value}
	}
	return ing
}

func newForwardedForPod(t *testing.T, features []string, objs ...client.Object) (testPod, *record.FakeRecorder) {
	t.Helper()
	pod := newTestPods(t, []string{"loxilb-ingress-aaaaa"}, objs...)[0]
	recorder := record.NewFakeRecorder(100)
	pod.r.Recorder = recorder
	pod.loxilb.mu.Lock()
	pod.loxilb.features = features
	pod.loxilb.mu.Unlock()
	return pod, recorder
}

// forwardedForRules returns forwarded_for of each rule in loxilb, by host.
func forwardedForRules(lb *fakeLoxilb) map[string]bool {
	lb.mu.Lock()
	defer lb.mu.Unlock()
	out := map[string]bool{}
	for _, rule := range lb.rules {
		out[rule.Service.Host] = rule.Service.ForwardedFor
	}
	return out
}

func versionQueries(lb *fakeLoxilb) int {
	lb.mu.Lock()
	defer lb.mu.Unlock()
	return lb.versionQueries
}

func assertForwardedFor(t *testing.T, lb *fakeLoxilb, want bool) {
	t.Helper()
	got := forwardedForRules(lb)
	if len(got) != 2 {
		t.Fatalf("rules by host = %v, want the HTTP and the HTTPS host", got)
	}
	for host, on := range got {
		if on != want {
			t.Errorf("forwarded_for of %s = %v, want %v", host, on, want)
		}
	}
}

func setForwardedForAnnotation(t *testing.T, c client.Client, value string) {
	t.Helper()
	ing := getIngress(t, c)
	if ing.Annotations == nil {
		ing.Annotations = map[string]string{}
	}
	if value == "" {
		delete(ing.Annotations, pkg.ForwardedForAnnotation)
	} else {
		ing.Annotations[pkg.ForwardedForAnnotation] = value
	}
	if err := c.Update(context.Background(), ing); err != nil {
		t.Fatal(err)
	}
}

func TestForwardedForAnnotationSetsRules(t *testing.T) {
	ctx := context.Background()
	pod, recorder := newForwardedForPod(t, []string{"other", loxiapi.FeatureForwardedFor},
		append(webBackend(), forwardedForIngress("true"))...)

	// Both the HTTP and the HTTPS rule get the field, and they aren't installed again while
	// nothing changes. The version is read once.
	for i := 0; i < 2; i++ {
		if _, err := pod.r.Reconcile(ctx, webReq); err != nil {
			t.Fatal(err)
		}
	}
	assertForwardedFor(t, pod.loxilb, true)
	if got := ruleCreates(pod.loxilb); got != 2 {
		t.Fatalf("rules were created %d times, want 2", got)
	}
	if got := versionQueries(pod.loxilb); got != 1 {
		t.Fatalf("version was read %d times, want once", got)
	}
	assertEvents(t, recorder)

	// Only "true" asks for the headers: the rules are installed again without the field.
	setForwardedForAnnotation(t, pod.r.Client, "yes")
	if _, err := pod.r.Reconcile(ctx, webReq); err != nil {
		t.Fatal(err)
	}
	assertForwardedFor(t, pod.loxilb, false)
	if got := ruleCreates(pod.loxilb); got != 4 {
		t.Fatalf("rules were created %d times, want 4", got)
	}

	// The annotation comes back and the rules follow it.
	setForwardedForAnnotation(t, pod.r.Client, "true")
	if _, err := pod.r.Reconcile(ctx, webReq); err != nil {
		t.Fatal(err)
	}
	assertForwardedFor(t, pod.loxilb, true)

	// Without the annotation the rules go back to loxilb's default.
	setForwardedForAnnotation(t, pod.r.Client, "")
	if _, err := pod.r.Reconcile(ctx, webReq); err != nil {
		t.Fatal(err)
	}
	assertForwardedFor(t, pod.loxilb, false)
	assertEvents(t, recorder)
}

func TestForwardedForWithoutFeature(t *testing.T) {
	ctx := context.Background()
	pod, recorder := newForwardedForPod(t, nil, append(webBackend(), forwardedForIngress("true"))...)

	// loxilb would drop the field, so it isn't sent, and the rules aren't installed again on
	// every reconcile. The Ingress is told why.
	for i := 0; i < 2; i++ {
		if _, err := pod.r.Reconcile(ctx, webReq); err != nil {
			t.Fatal(err)
		}
	}
	assertForwardedFor(t, pod.loxilb, false)
	if got := ruleCreates(pod.loxilb); got != 2 {
		t.Fatalf("rules were created %d times, want 2", got)
	}
	assertEvents(t, recorder,
		"Warning "+forwardedForIgnoredReason+" loxilb.io/forwarded-for is ignored: loxilb doesn't list the feature forwarded_for",
		"Warning "+forwardedForIgnoredReason)
	// The rules are served all the same.
	assertMark(t, getIngress(t, pod.r.Client), pod.markKey, "1")
}

func TestForwardedForWaitsForLoxilbVersion(t *testing.T) {
	ctx := context.Background()
	pod, _ := newForwardedForPod(t, []string{loxiapi.FeatureForwardedFor},
		append(webBackend(), forwardedForIngress(""))...)
	pod.loxilb.mu.Lock()
	pod.loxilb.versionFailing = true
	pod.loxilb.mu.Unlock()

	// An Ingress without the annotation doesn't need the version.
	if _, err := pod.r.Reconcile(ctx, webReq); err != nil {
		t.Fatal(err)
	}
	if got := versionQueries(pod.loxilb); got != 0 {
		t.Fatalf("version was read %d times, want none", got)
	}

	// With the annotation, the Ingress waits for the version and keeps its rules meanwhile.
	setForwardedForAnnotation(t, pod.r.Client, "true")
	if _, err := pod.r.Reconcile(ctx, webReq); err == nil {
		t.Fatal("reconcile succeeded without the version of loxilb")
	}
	assertForwardedFor(t, pod.loxilb, false)
	if got := ruleCreates(pod.loxilb); got != 2 {
		t.Fatalf("rules were created %d times, want 2", got)
	}

	pod.loxilb.mu.Lock()
	pod.loxilb.versionFailing = false
	pod.loxilb.mu.Unlock()
	if _, err := pod.r.Reconcile(ctx, webReq); err != nil {
		t.Fatal(err)
	}
	assertForwardedFor(t, pod.loxilb, true)
}

func TestForwardedForIgnoredOnDirectLoadBalance(t *testing.T) {
	ctx := context.Background()
	ingress := testIngress("/", 1)
	ingress.Annotations = map[string]string{
		pkg.DirectLBServiceAnnotation: "web",
		pkg.ForwardedForAnnotation:    "true",
	}
	pod, recorder := newForwardedForPod(t, []string{loxiapi.FeatureForwardedFor},
		testService("web", corev1.ServicePort{Name: "http", Port: 80, TargetPort: intstr.FromInt32(8000)}),
		testSlice("web", "web-1", []slicePort{{name: strPtr("http"), port: 8000}}, "10.1.0.1"),
		ingress,
	)

	// loxilb would refuse the field on these rules (see refusedForwardedFor).
	if _, err := pod.r.Reconcile(ctx, webReq); err != nil {
		t.Fatal(err)
	}
	if got := ruleCreates(pod.loxilb); got != 1 {
		t.Fatalf("rules were created %d times, want 1", got)
	}
	assertEvents(t, recorder,
		"Warning "+forwardedForIgnoredReason+" loxilb.io/forwarded-for is ignored: the rules of a direct-loadbalance Ingress don't take it")
}
