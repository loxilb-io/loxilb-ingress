package managers

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	loxiapi "github.com/loxilb-io/kube-loxilb/pkg/api"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"loxilb.io/loxilb-ingress-manager/pkg"
)

// dupIngresses returns two Ingresses with the same host and path: dup-old to the web Service and
// the newer dup-new to the api Service. The names sort the other way round than the ages.
func dupIngresses() (older, newer *netv1.Ingress) {
	older = namedIngress("dup-old", "web")
	older.CreationTimestamp = metav1.NewTime(time.Unix(2000, 0))
	newer = namedIngress("dup-new", "api")
	newer.CreationTimestamp = metav1.NewTime(time.Unix(3000, 0))
	return older, newer
}

func apiBackend() []client.Object {
	return []client.Object{
		testService("api", corev1.ServicePort{Name: "http", Port: 80, TargetPort: intstr.FromInt32(9000)}),
		testSlice("api", "api-1", []slicePort{{name: strPtr("http"), port: 9000}}, "10.2.0.1"),
	}
}

func newDupTestPod(t *testing.T, objs ...client.Object) (testPod, *record.FakeRecorder) {
	t.Helper()
	objs = append(objs, webBackend()...)
	objs = append(objs, apiBackend()...)
	pod := newTestPods(t, []string{"loxilb-ingress-aaaaa"}, objs...)[0]
	recorder := record.NewFakeRecorder(100)
	pod.r.Recorder = recorder
	return pod, recorder
}

// installedRules returns "name path -> endpoints" of every rule, sorted.
func installedRules(lb *fakeLoxilb) []string {
	lb.mu.Lock()
	defer lb.mu.Unlock()
	out := []string{}
	for _, rule := range lb.rules {
		out = append(out, rule.Service.Name+" "+rule.Service.PathPrefix+" -> "+strings.Join(epStrings(rule.Endpoints), ","))
	}
	sort.Strings(out)
	return out
}

// assertRules checks the rules of loxilb, and that each of them gets the requests of its path.
func assertRules(t *testing.T, lb *fakeLoxilb, want ...string) {
	t.Helper()
	got := installedRules(lb)
	if strings.Join(got, "; ") != strings.Join(want, "; ") {
		t.Fatalf("loxilb rules = %v, want %v", got, want)
	}
	if unserved := lb.unservedRules(); len(unserved) != 0 {
		t.Fatalf("loxilb has the rules %v but doesn't send their requests to their endpoints", unserved)
	}
}

// ruleModes returns "path mode" of every rule, sorted.
func ruleModes(lb *fakeLoxilb) []string {
	lb.mu.Lock()
	defer lb.mu.Unlock()
	out := []string{}
	for _, rule := range lb.rules {
		out = append(out, rule.Service.PathPrefix+" "+string(rule.Service.PathMatchMode))
	}
	sort.Strings(out)
	return out
}

// withPath returns the first path of the Ingress with another path, path type and backend.
func withPath(ing *netv1.Ingress, path string, pathType netv1.PathType, backend string) netv1.HTTPIngressPath {
	out := *ing.Spec.Rules[0].HTTP.Paths[0].DeepCopy()
	out.Path = path
	out.PathType = &pathType
	out.Backend.Service.Name = backend
	return out
}

func ingressNamed(t *testing.T, c client.Client, name string) *netv1.Ingress {
	t.Helper()
	ing := &netv1.Ingress{}
	if err := c.Get(context.Background(), reqFor(name).NamespacedName, ing); err != nil {
		t.Fatal(err)
	}
	return ing
}

func drainEvents(recorder *record.FakeRecorder) []string {
	events := []string{}
	for {
		select {
		case e := <-recorder.Events:
			events = append(events, e)
		default:
			return events
		}
	}
}

const (
	oldRule = "default_dup-old / -> 10.1.0.1:8000"
	newRule = "default_dup-new / -> 10.2.0.1:9000"
)

func TestOldestIngressGetsSharedPath(t *testing.T) {
	ctx := context.Background()
	older, newer := dupIngresses()
	pod, recorder := newDupTestPod(t, older, newer)

	// The newer Ingress is reconciled first. It leaves the path to the older one, which isn't
	// installed yet, and isn't retried like a backend that isn't ready.
	res, err := pod.r.Reconcile(ctx, reqFor("dup-new"))
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter != resyncInterval {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, resyncInterval)
	}
	assertRules(t, pod.loxilb)

	reconcileOK(t, pod.r, "dup-old")
	assertRules(t, pod.loxilb, oldRule)

	// From then on neither takes the rule from the other.
	settled := ruleCreates(pod.loxilb)
	for _, name := range []string{"dup-new", "dup-old", "dup-new", "dup-old"} {
		reconcileOK(t, pod.r, name)
		assertRules(t, pod.loxilb, oldRule)
	}
	if got := ruleCreates(pod.loxilb); got != settled {
		t.Fatalf("rule was created %d more times, want none", got-settled)
	}

	// Only the Ingress that serves the path reports as programmed, and the other one says why.
	assertMark(t, ingressNamed(t, pod.r.Client, "dup-old"), pod.markKey, "1")
	assertMark(t, ingressNamed(t, pod.r.Client, "dup-new"), pod.markKey, "")
	events := drainEvents(recorder)
	if len(events) == 0 {
		t.Fatal("no event for the Ingress that lost the path")
	}
	for _, e := range events {
		if !strings.Contains(e, "Warning "+pathConflictReason) || !strings.Contains(e, "default/dup-old") {
			t.Fatalf("unexpected event %q", e)
		}
	}
}

func TestSharedPathGoesToNextIngressWhenOwnerIsDeleted(t *testing.T) {
	for _, order := range [][]string{{"dup-old", "dup-new"}, {"dup-new", "dup-old"}} {
		t.Run("reconciled "+strings.Join(order, " then "), func(t *testing.T) {
			older, newer := dupIngresses()
			pod, _ := newDupTestPod(t, older, newer)
			reconcileOK(t, pod.r, "dup-old")
			reconcileOK(t, pod.r, "dup-new")
			assertRules(t, pod.loxilb, oldRule)

			// Whichever is reconciled first after the delete, the remaining Ingress ends up with the rule.
			deleteIngress(t, pod.r.Client, "dup-old")
			for _, name := range order {
				reconcileOK(t, pod.r, name)
			}
			assertRules(t, pod.loxilb, newRule)
			assertMark(t, ingressNamed(t, pod.r.Client, "dup-new"), pod.markKey, "1")
		})
	}
}

func TestSharedPathLeavesOtherPathsInstalled(t *testing.T) {
	ctx := context.Background()
	older, newer := dupIngresses()
	paths := &newer.Spec.Rules[0].HTTP.Paths
	own := (*paths)[0]
	own.Path = "/own"
	*paths = append(*paths, own)
	pod, _ := newDupTestPod(t, older, newer)

	reconcileOK(t, pod.r, "dup-old")
	res, err := pod.r.Reconcile(ctx, reqFor("dup-new"))
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter != resyncInterval {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, resyncInterval)
	}
	assertRules(t, pod.loxilb, "default_dup-new /own -> 10.2.0.1:9000", oldRule)
	// The shared path answers with the other Ingress's backend, so this one isn't reported.
	assertMark(t, ingressNamed(t, pod.r.Client, "dup-new"), pod.markKey, "")
}

func TestBackendNotReadyStillRetriesWithSharedPath(t *testing.T) {
	ctx := context.Background()
	older, newer := dupIngresses()
	paths := &newer.Spec.Rules[0].HTTP.Paths
	missing := (*paths)[0]
	missing.Path = "/missing"
	missing.Backend = netv1.IngressBackend{Service: &netv1.IngressServiceBackend{Name: "nowhere", Port: byNumber(80)}}
	*paths = append(*paths, missing)
	pod, _ := newDupTestPod(t, older, newer)

	res, err := pod.r.Reconcile(ctx, reqFor("dup-new"))
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter != backendRetryInterval {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, backendRetryInterval)
	}
}

func TestRulePathOwners(t *testing.T) {
	older, newer := dupIngresses()

	exact := namedIngress("exact", "web")
	exact.CreationTimestamp = metav1.NewTime(time.Unix(2500, 0))
	exactType := netv1.PathTypeExact
	exact.Spec.Rules[0].HTTP.Paths[0].PathType = &exactType

	https := tlsIngress("https", "tls")
	https.Spec.Rules[0].Host = older.Spec.Rules[0].Host
	https.Spec.TLS[0].Hosts = []string{older.Spec.Rules[0].Host}

	otherClass := namedIngress("a-other-class", "web")
	otherClass.CreationTimestamp = metav1.NewTime(time.Unix(1000, 0))
	className := "nginx"
	otherClass.Spec.IngressClassName = &className

	direct := namedIngress("a-direct", "web")
	direct.CreationTimestamp = metav1.NewTime(time.Unix(1000, 0))
	direct.Annotations = map[string]string{pkg.DirectLBServiceAnnotation: "web"}

	r := newTestReconciler(t, older, newer, exact, https, otherClass, direct)
	owners, err := r.rulePathOwners(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	host := older.Spec.Rules[0].Host
	want := map[rulePath]string{
		// Older than dup-new and than the Ingress with the other path type, which asks for the
		// same host and path; the Ingress of another class and the direct-loadbalance one are
		// older still but install no such rule.
		{port: 80, host: host, path: "/"}: "dup-old",
		// Another port is another rule.
		{port: 443, host: host, path: "/"}: "https",
	}
	if len(owners) != len(want) {
		t.Fatalf("owners = %v, want %d entries", owners, len(want))
	}
	for path, name := range want {
		if owners[path].Name != name {
			t.Errorf("owner of %s = %q, want %q", path, owners[path].Name, name)
		}
	}
}

// The owners are worked out from the Ingress alone, the rules from createLoxiModelList. Both have
// to name a rule the same way.
func TestIngressRulePathsMatchInstalledRules(t *testing.T) {
	plain := twoPathIngress()
	exactType := netv1.PathTypeExact
	plain.Spec.Rules[0].HTTP.Paths[1].PathType = &exactType
	// A Prefix path with "/" at its end is the path without it; an Exact one is not.
	paths := &plain.Spec.Rules[0].HTTP.Paths
	*paths = append(*paths,
		withPath(plain, "/slash/", netv1.PathTypePrefix, "web"),
		withPath(plain, "/slash/", netv1.PathTypeExact, "web"),
		withPath(plain, "/specific/", netv1.PathTypeImplementationSpecific, "web"),
	)

	https := tlsIngress("https", "tls")
	mixed := tlsIngress("mixed", "tls")
	mixed.Spec.Rules = append(mixed.Spec.Rules, *namedIngress("x", "web").Spec.Rules[0].DeepCopy())
	mixed.Spec.Rules[1].Host = "plain.example.com"

	for _, ing := range []*netv1.Ingress{plain, https, mixed} {
		objs := append(webBackend(), apiBackend()...)
		r := newTestReconciler(t, objs...)
		models, skipped, err := r.createLoxiModelList(context.Background(), ing, nil, nil)
		if err != nil || len(skipped) != 0 {
			t.Fatalf("%s: err = %v, skipped = %v", ing.Name, err, skipped)
		}

		installed := map[rulePath]int{}
		for _, model := range models {
			installed[rulePathOf(model.Service)]++
		}
		asked := map[rulePath]int{}
		for _, path := range r.ingressRulePaths(ing) {
			asked[path]++
		}
		if len(installed) != len(asked) || len(installed) == 0 {
			t.Fatalf("%s: installed %v, asked %v", ing.Name, installed, asked)
		}
		for path, n := range installed {
			if asked[path] != n {
				t.Fatalf("%s: installed %v, asked %v", ing.Name, installed, asked)
			}
		}
	}
}

func TestIngressesSharingRulePaths(t *testing.T) {
	older, newer := dupIngresses()
	unrelated := namedIngress("unrelated", "web")
	unrelated.Spec.Rules[0].Host = "other.example.com"
	otherClass := namedIngress("other-class", "web")
	className := "nginx"
	otherClass.Spec.IngressClassName = &className

	r := newTestReconciler(t, older, newer, unrelated, otherClass)
	names := func(obj client.Object) []string {
		out := []string{}
		for _, req := range r.ingressesSharingRulePaths(context.Background(), obj) {
			out = append(out, req.Name)
		}
		sort.Strings(out)
		return out
	}

	if got := names(older); len(got) != 1 || got[0] != "dup-new" {
		t.Fatalf("Ingresses sharing with dup-old = %v, want [dup-new]", got)
	}
	if got := names(unrelated); len(got) != 0 {
		t.Fatalf("Ingresses sharing with unrelated = %v, want none", got)
	}
	// An Ingress that left the class gives its paths up: the loxilb Ingresses that ask for them
	// are reconciled.
	if got := names(otherClass); len(got) != 2 {
		t.Fatalf("Ingresses sharing with the Ingress of another class = %v, want both", got)
	}
}

func TestLoxilbPath(t *testing.T) {
	prefix, exact, specific := netv1.PathTypePrefix, netv1.PathTypeExact, netv1.PathTypeImplementationSpecific
	tests := []struct {
		path     string
		pathType *netv1.PathType
		wantPath string
		wantMode loxiapi.PathMatchModeType
	}{
		{"/", &prefix, "/", loxiapi.PathMatchModePrefix},
		{"/api", &prefix, "/api", loxiapi.PathMatchModePrefix},
		// A Prefix path matches with and without the "/" at its end.
		{"/api/", &prefix, "/api", loxiapi.PathMatchModePrefix},
		{"/api/v1/", &prefix, "/api/v1", loxiapi.PathMatchModePrefix},
		// An Exact path is the path as it is written.
		{"/", &exact, "/", loxiapi.PathMatchModeExact},
		{"/api", &exact, "/api", loxiapi.PathMatchModeExact},
		{"/api/", &exact, "/api/", loxiapi.PathMatchModeExact},
		// loxilb has no mode for ImplementationSpecific, the only type that may have no path.
		{"/api", &specific, "/api", loxiapi.PathMatchModePrefix},
		{"/api/", &specific, "/api", loxiapi.PathMatchModePrefix},
		{"", &specific, "/", loxiapi.PathMatchModePrefix},
		{"/api", nil, "/api", loxiapi.PathMatchModePrefix},
	}

	for _, tt := range tests {
		pathType := "none"
		if tt.pathType != nil {
			pathType = string(*tt.pathType)
		}
		gotPath, gotMode := loxilbPath(netv1.HTTPIngressPath{Path: tt.path, PathType: tt.pathType})
		if gotPath != tt.wantPath || gotMode != tt.wantMode {
			t.Errorf("%s path %q = %q %s, want %q %s", pathType, tt.path, gotPath, gotMode, tt.wantPath, tt.wantMode)
		}
	}
}

// With one ImplementationSpecific path loxilb refused the rules of the whole Ingress, also those
// of its Prefix paths.
func TestImplementationSpecificPathIsInstalledAsPrefix(t *testing.T) {
	ing := namedIngress("specific", "web")
	ing.Spec.Rules[0].HTTP.Paths = []netv1.HTTPIngressPath{
		withPath(ing, "/is-probe", netv1.PathTypeImplementationSpecific, "web"),
		withPath(ing, "/px-probe", netv1.PathTypePrefix, "api"),
	}
	pod, recorder := newDupTestPod(t, ing)

	reconcileOK(t, pod.r, "specific")
	assertRules(t, pod.loxilb, "default_specific /is-probe -> 10.1.0.1:8000", "default_specific /px-probe -> 10.2.0.1:9000")
	if got := strings.Join(ruleModes(pod.loxilb), "; "); got != "/is-probe prefix; /px-probe prefix" {
		t.Fatalf("path match modes = %q, want prefix for both", got)
	}
	assertMark(t, ingressNamed(t, pod.r.Client, "specific"), pod.markKey, "1")
	if events := drainEvents(recorder); len(events) != 0 {
		t.Fatalf("unexpected events %v", events)
	}
}

func TestRulesLoxilbRefusesAreToldInAnEvent(t *testing.T) {
	pod, recorder := newDupTestPod(t, namedIngress("refused", "web"))
	pod.loxilb.mu.Lock()
	pod.loxilb.refusing = true
	pod.loxilb.mu.Unlock()

	if _, err := pod.r.Reconcile(context.Background(), reqFor("refused")); err == nil {
		t.Fatal("reconcile succeeded with a loxilb that refuses the rules")
	}
	events := drainEvents(recorder)
	if len(events) != 1 || !strings.Contains(events[0], "Warning "+rulesNotInstalledReason) {
		t.Fatalf("events = %v, want one %s Warning", events, rulesNotInstalledReason)
	}
	assertMark(t, ingressNamed(t, pod.r.Client, "refused"), pod.markKey, "")
}

func TestHostAndPathListedTwiceInIngressGetsOneRule(t *testing.T) {
	const web, api = "10.1.0.1:8000", "10.2.0.1:9000"
	path := func(path string, pathType netv1.PathType, backend string) netv1.HTTPIngressPath {
		return withPath(namedIngress("twice", "web"), path, pathType, backend)
	}
	tests := []struct {
		name     string
		paths    []netv1.HTTPIngressPath
		wantRule string
		wantMode string
		// wantUsed is the path the Warning event names, "" when no path is left without its backend.
		wantUsed string
	}{
		{
			name:     "same path type, the first listed is used",
			paths:    []netv1.HTTPIngressPath{path("/", netv1.PathTypePrefix, "web"), path("/", netv1.PathTypePrefix, "api")},
			wantRule: "default_twice / -> " + web,
			wantMode: "/ prefix",
			wantUsed: "the Prefix path to the Service web",
		},
		{
			name:     "Exact paths, the first listed is used",
			paths:    []netv1.HTTPIngressPath{path("/x", netv1.PathTypeExact, "api"), path("/x", netv1.PathTypeExact, "web")},
			wantRule: "default_twice /x -> " + api,
			wantMode: "/x exact",
			wantUsed: "the Exact path to the Service api",
		},
		{
			// The Prefix path also gets the requests of the Exact path. With the Exact path, the
			// requests below it would have no backend.
			name:     "Exact then Prefix, the Prefix path is used",
			paths:    []netv1.HTTPIngressPath{path("/x", netv1.PathTypeExact, "web"), path("/x", netv1.PathTypePrefix, "api")},
			wantRule: "default_twice /x -> " + api,
			wantMode: "/x prefix",
			wantUsed: "the Prefix path to the Service api",
		},
		{
			name:     "Prefix then Exact, the Prefix path is used",
			paths:    []netv1.HTTPIngressPath{path("/x", netv1.PathTypePrefix, "api"), path("/x", netv1.PathTypeExact, "web")},
			wantRule: "default_twice /x -> " + api,
			wantMode: "/x prefix",
			wantUsed: "the Prefix path to the Service api",
		},
		{
			name:     "Prefix with and without the / at its end",
			paths:    []netv1.HTTPIngressPath{path("/t/", netv1.PathTypePrefix, "api"), path("/t", netv1.PathTypePrefix, "web")},
			wantRule: "default_twice /t -> " + api,
			wantMode: "/t prefix",
			wantUsed: "the Prefix path to the Service api",
		},
		{
			// Nothing is lost: the Prefix path serves what the Exact path asks for.
			name:     "Exact and Prefix to one backend",
			paths:    []netv1.HTTPIngressPath{path("/x", netv1.PathTypeExact, "web"), path("/x", netv1.PathTypePrefix, "web")},
			wantRule: "default_twice /x -> " + web,
			wantMode: "/x prefix",
		},
		{
			name:     "the same path with and without the / at its end to one backend",
			paths:    []netv1.HTTPIngressPath{path("/t", netv1.PathTypePrefix, "web"), path("/t/", netv1.PathTypePrefix, "web")},
			wantRule: "default_twice /t -> " + web,
			wantMode: "/t prefix",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ing := namedIngress("twice", "web")
			ing.Spec.Rules[0].HTTP.Paths = tt.paths
			pod, recorder := newDupTestPod(t, ing)

			// The path left out isn't retried like a backend that isn't ready.
			res, err := pod.r.Reconcile(context.Background(), reqFor("twice"))
			if err != nil {
				t.Fatal(err)
			}
			if res.RequeueAfter != resyncInterval {
				t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, resyncInterval)
			}
			assertRules(t, pod.loxilb, tt.wantRule)
			if got := strings.Join(ruleModes(pod.loxilb), "; "); got != tt.wantMode {
				t.Fatalf("path match modes = %q, want %q", got, tt.wantMode)
			}

			// The rules aren't installed again on the next reconciles.
			settled := ruleCreates(pod.loxilb)
			reconcileOK(t, pod.r, "twice")
			reconcileOK(t, pod.r, "twice")
			if got := ruleCreates(pod.loxilb); got != settled {
				t.Fatalf("rule was created %d more times, want none", got-settled)
			}
			assertRules(t, pod.loxilb, tt.wantRule)

			// The path answers with a backend of the Ingress itself, so the Ingress is reported.
			assertMark(t, ingressNamed(t, pod.r.Client, "twice"), pod.markKey, "1")
			events := drainEvents(recorder)
			if tt.wantUsed == "" {
				if len(events) != 0 {
					t.Fatalf("unexpected events %v", events)
				}
				return
			}
			if len(events) == 0 {
				t.Fatal("no event for the path that is left out")
			}
			for _, e := range events {
				if !strings.Contains(e, "Warning "+pathConflictReason) || !strings.Contains(e, tt.wantUsed+" is used") {
					t.Fatalf("unexpected event %q", e)
				}
			}
		})
	}
}

func TestChosenPathKeepsHostAndPathWhileItsBackendIsNotReady(t *testing.T) {
	ing := namedIngress("twice", "web")
	ing.Spec.Rules[0].HTTP.Paths = []netv1.HTTPIngressPath{
		withPath(ing, "/", netv1.PathTypePrefix, "nowhere"),
		withPath(ing, "/", netv1.PathTypePrefix, "web"),
	}
	pod, _ := newDupTestPod(t, ing)

	res, err := pod.r.Reconcile(context.Background(), reqFor("twice"))
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter != backendRetryInterval {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, backendRetryInterval)
	}
	assertRules(t, pod.loxilb)
}

func TestOldestIngressGetsSharedPathWhateverThePathType(t *testing.T) {
	tests := []struct {
		name      string
		olderPath string
		olderType netv1.PathType
		newerPath string
		newerType netv1.PathType
		wantRule  string
	}{
		{"Prefix and Exact", "/", netv1.PathTypePrefix, "/", netv1.PathTypeExact, oldRule},
		{"Exact and Prefix with / at its end", "/app", netv1.PathTypeExact, "/app/", netv1.PathTypePrefix, "default_dup-old /app -> 10.1.0.1:8000"},
		{"ImplementationSpecific and Prefix", "/app/", netv1.PathTypeImplementationSpecific, "/app", netv1.PathTypePrefix, "default_dup-old /app -> 10.1.0.1:8000"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			older, newer := dupIngresses()
			older.Spec.Rules[0].HTTP.Paths[0] = withPath(older, tt.olderPath, tt.olderType, "web")
			newer.Spec.Rules[0].HTTP.Paths[0] = withPath(newer, tt.newerPath, tt.newerType, "api")
			pod, recorder := newDupTestPod(t, older, newer)

			reconcileOK(t, pod.r, "dup-new")
			assertRules(t, pod.loxilb)
			reconcileOK(t, pod.r, "dup-old")
			reconcileOK(t, pod.r, "dup-new")
			assertRules(t, pod.loxilb, tt.wantRule)

			assertMark(t, ingressNamed(t, pod.r.Client, "dup-old"), pod.markKey, "1")
			assertMark(t, ingressNamed(t, pod.r.Client, "dup-new"), pod.markKey, "")
			events := drainEvents(recorder)
			if len(events) == 0 {
				t.Fatal("no event for the Ingress that lost the path")
			}
			for _, e := range events {
				if !strings.Contains(e, "Warning "+pathConflictReason) || !strings.Contains(e, "default/dup-old") {
					t.Fatalf("unexpected event %q", e)
				}
			}
		})
	}
}

// exactAndPrefixIngresses returns dupIngresses with the newer one asking for the path as Exact.
func exactAndPrefixIngresses() (older, newer *netv1.Ingress) {
	older, newer = dupIngresses()
	newer.Spec.Rules[0].HTTP.Paths[0] = withPath(newer, "/", netv1.PathTypeExact, "api")
	return older, newer
}

// loxilb removes the endpoints of a host and path with either of its rules. An Ingress that gets
// the path from one with the other path type must not end up with a rule and no endpoints.
func TestSharedPathWithAnotherPathTypeGoesToNextIngressWhenOwnerIsDeleted(t *testing.T) {
	for _, order := range [][]string{{"dup-old", "dup-new"}, {"dup-new", "dup-old"}} {
		t.Run("reconciled "+strings.Join(order, " then "), func(t *testing.T) {
			older, newer := exactAndPrefixIngresses()
			pod, _ := newDupTestPod(t, older, newer)
			reconcileOK(t, pod.r, "dup-old")
			reconcileOK(t, pod.r, "dup-new")
			assertRules(t, pod.loxilb, oldRule)

			deleteIngress(t, pod.r.Client, "dup-old")
			for _, name := range order {
				reconcileOK(t, pod.r, name)
			}
			// Reconciled first, the remaining Ingress waited and is retried.
			reconcileOK(t, pod.r, "dup-new")
			assertRules(t, pod.loxilb, newRule)
			assertMark(t, ingressNamed(t, pod.r.Client, "dup-new"), pod.markKey, "1")
		})
	}
}

func TestPathWaitsForRuleWithAnotherPathTypeToBeRemoved(t *testing.T) {
	ctx := context.Background()
	older, newer := exactAndPrefixIngresses()
	pod, _ := newDupTestPod(t, older, newer)
	reconcileOK(t, pod.r, "dup-old")
	reconcileOK(t, pod.r, "dup-new")

	// The rule of the deleted Ingress is still there: the path waits and is retried soon.
	deleteIngress(t, pod.r.Client, "dup-old")
	res, err := pod.r.Reconcile(ctx, reqFor("dup-new"))
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter != backendRetryInterval {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, backendRetryInterval)
	}
	assertRules(t, pod.loxilb, oldRule)

	reconcileOK(t, pod.r, "dup-old")
	assertRules(t, pod.loxilb)
	res, err = pod.r.Reconcile(ctx, reqFor("dup-new"))
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter != resyncInterval {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, resyncInterval)
	}
	assertRules(t, pod.loxilb, newRule)
}

// While a path waits, its requests still go to the backend of the Ingress that had it. So an
// Ingress that gets such a path next to one it already serves isn't reported as programmed until
// the path is installed as well.
func TestIngressIsNotReportedWhileAPathWaits(t *testing.T) {
	ctx := context.Background()
	const onlyRule = "default_dup-new /only -> 10.2.0.1:9000"
	older, newer := dupIngresses()
	newer.Spec.Rules[0].HTTP.Paths[0] = withPath(newer, "/only", netv1.PathTypePrefix, "api")
	pod, _ := newDupTestPod(t, older, newer)
	reconcileOK(t, pod.r, "dup-old")
	reconcileOK(t, pod.r, "dup-new")
	assertRules(t, pod.loxilb, onlyRule, oldRule)
	assertMark(t, ingressNamed(t, pod.r.Client, "dup-new"), pod.markKey, "1")

	// The path moves: the older Ingress goes away and the newer one asks for "/" as an Exact path.
	// The newer one is reconciled first, while the rule of the older one is still there.
	deleteIngress(t, pod.r.Client, "dup-old")
	changed := ingressNamed(t, pod.r.Client, "dup-new")
	changed.Spec.Rules[0].HTTP.Paths = append(changed.Spec.Rules[0].HTTP.Paths, withPath(changed, "/", netv1.PathTypeExact, "api"))
	changed.Generation = 2
	if err := pod.r.Client.Update(ctx, changed); err != nil {
		t.Fatal(err)
	}
	res, err := pod.r.Reconcile(ctx, reqFor("dup-new"))
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter != backendRetryInterval {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, backendRetryInterval)
	}
	assertRules(t, pod.loxilb, onlyRule, oldRule)
	assertMark(t, ingressNamed(t, pod.r.Client, "dup-new"), pod.markKey, "")

	reconcileOK(t, pod.r, "dup-old")
	reconcileOK(t, pod.r, "dup-new")
	assertRules(t, pod.loxilb, newRule, onlyRule)
	assertMark(t, ingressNamed(t, pod.r.Client, "dup-new"), pod.markKey, "2")
}

// An Ingress doesn't wait for its own rule: the rules of the Ingress are removed before they are
// installed with the other path type.
func TestIngressChangesPathTypeWithoutWaiting(t *testing.T) {
	ctx := context.Background()
	ing := namedIngress("dup-old", "web")
	pod, _ := newDupTestPod(t, ing)
	reconcileOK(t, pod.r, "dup-old")

	changed := ingressNamed(t, pod.r.Client, "dup-old")
	changed.Spec.Rules[0].HTTP.Paths[0] = withPath(changed, "/", netv1.PathTypeExact, "web")
	if err := pod.r.Client.Update(ctx, changed); err != nil {
		t.Fatal(err)
	}
	res, err := pod.r.Reconcile(ctx, reqFor("dup-old"))
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter != resyncInterval {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, resyncInterval)
	}
	assertRules(t, pod.loxilb, oldRule)
	if got := strings.Join(ruleModes(pod.loxilb), "; "); got != "/ exact" {
		t.Fatalf("path match modes = %q, want exact", got)
	}
}

func TestIngressesSharingRulePathsWhateverThePathType(t *testing.T) {
	app := namedIngress("app", "web")
	app.Spec.Rules[0].HTTP.Paths[0] = withPath(app, "/app", netv1.PathTypePrefix, "web")
	exact := namedIngress("app-exact", "web")
	exact.Spec.Rules[0].HTTP.Paths[0] = withPath(exact, "/app", netv1.PathTypeExact, "web")
	slash := namedIngress("app-slash", "web")
	slash.Spec.Rules[0].HTTP.Paths[0] = withPath(slash, "/app/", netv1.PathTypeImplementationSpecific, "web")
	// An Exact path with "/" at its end is another path.
	exactSlash := namedIngress("app-exact-slash", "web")
	exactSlash.Spec.Rules[0].HTTP.Paths[0] = withPath(exactSlash, "/app/", netv1.PathTypeExact, "web")

	r := newTestReconciler(t, app, exact, slash, exactSlash)
	got := []string{}
	for _, req := range r.ingressesSharingRulePaths(context.Background(), app) {
		got = append(got, req.Name)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != "app-exact,app-slash" {
		t.Fatalf("Ingresses sharing with app = %v, want [app-exact app-slash]", got)
	}
}
