package managers

import (
	"context"
	"strings"
	"testing"

	netv1 "k8s.io/api/networking/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// conflictReport is the report of an Ingress whose paths are left out for the mode of default/secure.
func conflictReport(generation string, paths string) string {
	return `{"generation":` + generation + `,"owner":"default/secure","differ":["mode"],"paths":` + paths + `}`
}

// mixedIngress is an Ingress created at the given second with the TLS host tlsHost and the plain
// host http.example.com, so it has one HTTPS path and one HTTP path.
func mixedIngress(name string, created int64) *netv1.Ingress {
	ing := portIngress(name, tlsHost, "/", created, true, nil)
	ing.Spec.Rules = append(ing.Spec.Rules, *ing.Spec.Rules[0].DeepCopy())
	ing.Spec.Rules[1].Host = "http.example.com"
	return ing
}

func TestClientCertConflictAnnotationKey(t *testing.T) {
	key, err := ClientCertConflictAnnotationKey("loxilb-ingress-x7k2p")
	if err != nil || key != "loxilb.io/client-cert-conflict.loxilb-ingress-x7k2p" {
		t.Fatalf("key = %q, err = %v", key, err)
	}

	// The part after "loxilb.io/" is limited to 63 characters, so Pod names to 42.
	if _, err := ClientCertConflictAnnotationKey(strings.Repeat("a", 42)); err != nil {
		t.Fatalf("a Pod name of 42 characters should fit: %v", err)
	}
	if _, err := ClientCertConflictAnnotationKey(strings.Repeat("a", 43)); err == nil {
		t.Fatal("expected error for a Pod name that does not fit")
	}
}

// Each Pod reports, under its own key, why it leaves out the HTTPS paths of an Ingress, whether the
// Ingress has other paths or not. The Ingress the port follows gets no report.
func TestClientCertConflictReportedPerPod(t *testing.T) {
	ctx := context.Background()
	secure := portIngress("secure", "secure.example.com", "/", 1000, false, requiredWith(frontendSecretName))
	plain := portIngress("plain", tlsHost, "/", 2000, true, nil)
	mixed := mixedIngress("mixed", 3000)
	mixed.Spec.Rules[0].Host = "mixed.example.com"
	mixed.Spec.TLS[0].Hosts = []string{"mixed.example.com"}
	pods := newTestPods(t, []string{"loxilb-ingress-aaaaa", "loxilb-ingress-bbbbb"}, append(append(webBackend(), portSecrets(t)...), secure, plain, mixed)...)

	for _, pod := range pods {
		pod.r.Recorder = record.NewFakeRecorder(100)
		for _, name := range []string{"plain", "mixed", "secure"} {
			if _, err := pod.r.Reconcile(ctx, reqFor(name)); err != nil {
				t.Fatalf("reconcile %s: %v", name, err)
			}
		}
	}

	for _, pod := range pods {
		assertMark(t, ingressNamed(t, pod.r.Client, "plain"), pod.conflictKey, conflictReport("1", "1"))
		assertMark(t, ingressNamed(t, pod.r.Client, "mixed"), pod.conflictKey, conflictReport("1", "1"))
		assertMark(t, ingressNamed(t, pod.r.Client, "secure"), pod.conflictKey, "")
	}

	// The same report isn't written again.
	patches := &patchCounter{Client: pods[0].r.Client, key: pods[0].conflictKey}
	pods[0].r.Client = patches
	reconcileOK(t, pods[0].r, "mixed")
	reconcileOK(t, pods[0].r, "plain")
	if patches.n != 0 {
		t.Fatalf("the report was written again %d time(s)", patches.n)
	}
}

// patchCounter counts the patches that name key.
type patchCounter struct {
	client.Client
	key string
	n   int
}

func (p *patchCounter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if data, err := patch.Data(obj); err == nil && strings.Contains(string(data), p.key) {
		p.n++
	}
	return p.Client.Patch(ctx, obj, patch, opts...)
}

// The report follows the generation and the paths left out, and goes away once the paths are
// installed.
func TestClientCertConflictReportFollowsTheIngress(t *testing.T) {
	ctx := context.Background()
	pod, _ := newPortTestPod(t,
		portIngress("secure", "secure.example.com", "/", 1000, false, requiredWith(frontendSecretName)),
		mixedIngress("mixed", 2000))
	c := pod.r.Client

	reconcileOK(t, pod.r, "secure")
	reconcileOK(t, pod.r, "mixed")
	assertMark(t, ingressNamed(t, c, "mixed"), pod.conflictKey, conflictReport("1", "1"))

	mixed := ingressNamed(t, c, "mixed")
	extra := *mixed.Spec.Rules[0].HTTP.Paths[0].DeepCopy()
	extra.Path = "/v2"
	mixed.Spec.Rules[0].HTTP.Paths = append(mixed.Spec.Rules[0].HTTP.Paths, extra)
	mixed.Generation = 2
	if err := c.Update(ctx, mixed); err != nil {
		t.Fatal(err)
	}
	reconcileOK(t, pod.r, "mixed")
	assertMark(t, ingressNamed(t, c, "mixed"), pod.conflictKey, conflictReport("2", "2"))

	// The Ingress asks for the setting of the port now.
	mixed = ingressNamed(t, c, "mixed")
	mixed.Annotations = requiredWith(frontendSecretName)
	if err := c.Update(ctx, mixed); err != nil {
		t.Fatal(err)
	}
	reconcileOK(t, pod.r, "mixed")
	mixed = ingressNamed(t, c, "mixed")
	assertMark(t, mixed, pod.conflictKey, "")
	assertMark(t, mixed, pod.markKey, "2")
}

func TestClientCertConflictReportRemovedWhenTheOwnerIsDeleted(t *testing.T) {
	pod, _ := newPortTestPod(t,
		portIngress("secure", "secure.example.com", "/", 1000, false, requiredWith(frontendSecretName)),
		portIngress("plain", tlsHost, "/", 2000, true, nil))

	reconcileOK(t, pod.r, "secure")
	reconcileOK(t, pod.r, "plain")
	assertMark(t, ingressNamed(t, pod.r.Client, "plain"), pod.conflictKey, conflictReport("1", "1"))

	deleteIngress(t, pod.r.Client, "secure")
	reconcileOK(t, pod.r, "secure")
	reconcileOK(t, pod.r, "plain")
	plain := ingressNamed(t, pod.r.Client, "plain")
	assertMark(t, plain, pod.conflictKey, "")
	assertMark(t, plain, pod.markKey, "1")
}

// An Ingress that leaves the loxilb class, or whose rules can't be built, loses the report too.
func TestClientCertConflictReportRemovedWhenNothingIsInstalled(t *testing.T) {
	tests := []struct {
		name   string
		change func(*netv1.Ingress)
	}{
		{"left the loxilb class", func(ing *netv1.Ingress) {
			nginx := "nginx"
			ing.Spec.IngressClassName = &nginx
		}},
		{"mTLS annotations can't be used", func(ing *netv1.Ingress) {
			for k, v := range requiredWith("missing") {
				ing.Annotations[k] = v
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			pod, _ := newPortTestPod(t,
				portIngress("secure", "secure.example.com", "/", 1000, false, requiredWith(frontendSecretName)),
				mixedIngress("mixed", 2000))
			c := pod.r.Client
			reconcileOK(t, pod.r, "secure")
			reconcileOK(t, pod.r, "mixed")

			mixed := ingressNamed(t, c, "mixed")
			assertMark(t, mixed, pod.conflictKey, conflictReport("1", "1"))
			tt.change(mixed)
			if err := c.Update(ctx, mixed); err != nil {
				t.Fatal(err)
			}
			// The reconcile may fail; the report goes either way.
			_, _ = pod.r.Reconcile(ctx, reqFor("mixed"))
			assertMark(t, ingressNamed(t, c, "mixed"), pod.conflictKey, "")
		})
	}
}

// Someone else removes the report while the conflict lasts: the next reconcile writes it again.
func TestClientCertConflictReportWrittenAgain(t *testing.T) {
	ctx := context.Background()
	pod, _ := newPortTestPod(t,
		portIngress("secure", "secure.example.com", "/", 1000, false, requiredWith(frontendSecretName)),
		mixedIngress("mixed", 2000))
	c := pod.r.Client
	reconcileOK(t, pod.r, "secure")
	reconcileOK(t, pod.r, "mixed")

	mixed := ingressNamed(t, c, "mixed")
	delete(mixed.Annotations, pod.conflictKey)
	if err := c.Update(ctx, mixed); err != nil {
		t.Fatal(err)
	}
	reconcileOK(t, pod.r, "mixed")
	assertMark(t, ingressNamed(t, c, "mixed"), pod.conflictKey, conflictReport("1", "1"))
}

func TestClientCertConflictReportDisabledWithoutKey(t *testing.T) {
	pod, recorder := newPortTestPod(t,
		portIngress("secure", "secure.example.com", "/", 1000, false, requiredWith(frontendSecretName)),
		mixedIngress("mixed", 2000))
	pod.r.ConflictKey = ""
	reconcileOK(t, pod.r, "secure")
	reconcileOK(t, pod.r, "mixed")

	for key := range ingressNamed(t, pod.r.Client, "mixed").Annotations {
		if isClientCertConflictAnnotation(key) {
			t.Fatalf("unexpected report %s", key)
		}
	}
	assertEvents(t, recorder, "Warning ClientCertConflict")
}

// A Pod's mark and its conflict report never show together, whichever way the conflict goes.
func TestClientCertConflictReportNeverNextToTheMark(t *testing.T) {
	ctx := context.Background()
	pod, _ := newPortTestPod(t,
		portIngress("secure", "secure.example.com", "/", 1000, false, requiredWith(frontendSecretName)),
		mixedIngress("mixed", 2000))
	c := pod.r.Client
	watcher := &reportWatcher{Client: c, t: t, pod: pod}
	pod.r.Client = watcher
	reconcileOK(t, pod.r, "secure")

	set := func(annotations map[string]string) {
		t.Helper()
		mixed := ingressNamed(t, c, "mixed")
		for _, k := range []string{mtlsFrontendModeAnnotation, mtlsFrontendSecretAnnotation} {
			delete(mixed.Annotations, k)
		}
		if mixed.Annotations == nil {
			mixed.Annotations = map[string]string{}
		}
		for k, v := range annotations {
			mixed.Annotations[k] = v
		}
		if err := c.Update(ctx, mixed); err != nil {
			t.Fatal(err)
		}
		reconcileOK(t, pod.r, "mixed")
	}

	reconcileOK(t, pod.r, "mixed")
	assertMark(t, ingressNamed(t, c, "mixed"), pod.conflictKey, conflictReport("1", "1"))
	set(requiredWith(frontendSecretName))
	assertMark(t, ingressNamed(t, c, "mixed"), pod.markKey, "1")
	set(nil)
	assertMark(t, ingressNamed(t, c, "mixed"), pod.conflictKey, conflictReport("1", "1"))
	if watcher.patches < 4 {
		t.Fatalf("%d patches, want at least 4", watcher.patches)
	}
}

// reportWatcher fails the test when a patch leaves the Pod's mark next to its conflict report.
type reportWatcher struct {
	client.Client
	t       *testing.T
	pod     testPod
	patches int
}

func (w *reportWatcher) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if err := w.Client.Patch(ctx, obj, patch, opts...); err != nil {
		return err
	}
	w.patches++
	annotations := obj.GetAnnotations()
	_, marked := annotations[w.pod.markKey]
	_, reported := annotations[w.pod.conflictKey]
	if marked && reported {
		w.t.Errorf("patch %d left both %s and %s on %s: %v", w.patches, w.pod.markKey, w.pod.conflictKey, obj.GetName(), annotations)
	}
	return nil
}

// The conflict is over before the cache shows the report this Pod wrote: the report is removed
// anyway, before the mark is written.
func TestClientCertConflictReportRemovedBeforeTheCacheShowsIt(t *testing.T) {
	pod, _ := newPortTestPod(t,
		portIngress("secure", "secure.example.com", "/", 1000, false, requiredWith(frontendSecretName)),
		mixedIngress("mixed", 2000))
	c := pod.r.Client
	reconcileOK(t, pod.r, "secure")
	reconcileOK(t, pod.r, "mixed")
	assertMark(t, ingressNamed(t, c, "mixed"), pod.conflictKey, conflictReport("1", "1"))

	deleteIngress(t, c, "secure")
	pod.r.Client = &staleReports{Client: &reportWatcher{Client: c, t: t, pod: pod}, key: pod.conflictKey}
	reconcileOK(t, pod.r, "secure")
	reconcileOK(t, pod.r, "mixed")
	mixed := ingressNamed(t, c, "mixed")
	assertMark(t, mixed, pod.conflictKey, "")
	assertMark(t, mixed, pod.markKey, "1")
}

// staleReports reads Ingresses as a cache that hasn't seen the report under key yet.
type staleReports struct {
	client.Client
	key string
}

func (s *staleReports) Get(ctx context.Context, name client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if err := s.Client.Get(ctx, name, obj, opts...); err != nil {
		return err
	}
	if ing, ok := obj.(*netv1.Ingress); ok {
		delete(ing.Annotations, s.key)
	}
	return nil
}
