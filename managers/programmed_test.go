package managers

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	loxiapi "github.com/loxilb-io/kube-loxilb/pkg/api"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// fakeLoxilb serves the part of the loxilb REST API that the reconciler uses.
type fakeLoxilb struct {
	mu    sync.Mutex
	rules []loxiapi.LoadBalancerModel
	srv   *httptest.Server
	// failing makes every request fail, as a loxilb that isn't serving its API yet.
	failing bool
	// ruleCreates counts the rules created so far.
	ruleCreates int
	// refusing makes loxilb refuse every rule, as it does one it can't take.
	refusing bool
	// served holds the endpoints loxilb sends the requests of an address, port, host and path
	// to. Like loxilb, it keeps them without the path type: a rule installed for a path that has
	// endpoints replaces them, and removing a rule removes them, also for another rule of the path.
	served map[string][]string

	// certDir is where SNI certificates are read from when they are registered.
	certDir string
	// sni holds, per registered host, the certificate file content read at registration.
	// Like loxilb, it doesn't read the file again afterwards.
	sni map[string]string
	// sniRegistrations counts the certificates loaded so far.
	sniRegistrations int
	// sniStatusCodes makes a failed SNI call answer with an error status (400, 404, 409) instead
	// of 200, as newer loxilb builds do. The result text is the same either way.
	sniStatusCodes bool
	// sniLoseOnConflict drops a host's certificate right after refusing to register it again,
	// as a loxilb that restarts between two calls.
	sniLoseOnConflict bool

	// mixedClientCerts lists the rules posted while another rule on their address, port and
	// protocol had another client certificate setting. loxilb verifies client certificates one
	// way per port, and refuses such a rule; loxilb-ingress never posts one.
	mixedClientCerts []string

	// certStore makes loxilb take the client CA by certificate ID: it lists the capability and
	// serves /config/cert. Without it, loxilb answers neither, as builds before the capability.
	certStore bool
	// certs holds the stored certificates by ID.
	certs map[string]loxiapi.Cert
	// certPosts and certPuts count the certificates created and replaced so far.
	certPosts, certPuts int
	// certPutFails makes loxilb store a replaced certificate but answer 400, as when a listener
	// couldn't load it and kept the previous one.
	certPutFails bool

	// features is what loxilb lists in the features of GET /netlox/v1/version. Without
	// forwarded_for, loxilb takes the field of a rule and drops it, as builds before the feature.
	features []string
	// versionFailing makes GET /netlox/v1/version fail.
	versionFailing bool
	// versionQueries counts the version queries so far.
	versionQueries int
	// refusedForwardedFor lists the rules posted with forwarded_for that loxilb refuses: it takes
	// the field only on a fullproxy TCP rule whose backend protocol is http1. loxilb-ingress never
	// posts one.
	refusedForwardedFor []string
}

func newFakeLoxilb(t *testing.T) *fakeLoxilb {
	t.Helper()
	f := &fakeLoxilb{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.mixedClientCerts) > 0 {
			t.Errorf("rules posted to a port with another client certificate setting: %v", f.mixedClientCerts)
		}
		if len(f.refusedForwardedFor) > 0 {
			t.Errorf("rules posted with forwarded_for that loxilb refuses: %v", f.refusedForwardedFor)
		}
	})
	return f
}

// fakeClientCert is the client certificate setting of a rule, the way loxilb compares it.
func fakeClientCert(fe *loxiapi.MtlsFrontend) string {
	if fe == nil || fe.ClientCertMode == nil || *fe.ClientCertMode == "" || *fe.ClientCertMode == "disabled" {
		return "none"
	}
	ca, err := base64.StdEncoding.DecodeString(strings.TrimSpace(fe.ClientCaCertData))
	if err != nil {
		ca = []byte(fe.ClientCaCertData)
	}
	if fe.ClientCaCertId != "" {
		// loxilb compares IDs, not what they hold.
		ca = []byte("cert " + fe.ClientCaCertId)
	}
	cn := "no CN check"
	if fe.RequireClientCn != nil && *fe.RequireClientCn {
		cn = "CN " + fe.ClientCnPattern
	}
	return fmt.Sprintf("%s|%s|%s|%s", *fe.ClientCertMode, fe.ClientCaPath, bytes.TrimSpace(ca), cn)
}

func (f *fakeLoxilb) serve(w http.ResponseWriter, req *http.Request) {
	const base = "/netlox/v1/config/loadbalancer"
	const sniBase = "/netlox/v1/sni/certificates"
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failing {
		http.Error(w, "loxilb is not ready", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	switch {
	case req.Method == http.MethodGet && req.URL.Path == "/netlox/v1/version":
		f.versionQueries++
		if f.versionFailing {
			http.Error(w, "version is not available", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(loxiapi.VersionModel{
			Version:  "v0.9.9.2-test",
			Product:  loxiapi.ProductInferenceGateway,
			Features: f.features,
		})
		return
	case f.certStore && req.Method == http.MethodGet && req.URL.Path == "/netlox/v1/status/capabilities":
		_ = json.NewEncoder(w).Encode(loxiapi.CapabilityStatusList{Capabilities: []loxiapi.CapabilityStatus{
			{Name: loxiapi.CapabilityFrontendClientCACertID, Ready: true},
		}})
		return
	case f.certStore && strings.HasPrefix(req.URL.Path, certBase):
		f.serveCert(w, req)
		return
	case req.URL.Path == sniBase && (req.Method == http.MethodPost || req.Method == http.MethodDelete):
		// loxilb tells the outcome in the result. Older builds answer 200 also when the call failed.
		status, result := f.serveSNI(req)
		if f.sniStatusCodes {
			w.WriteHeader(status)
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"result": result})
		return
	case req.Method == http.MethodGet && req.URL.Path == base+"/all":
		_ = json.NewEncoder(w).Encode(loxiapi.LoadBalancerListModel{Item: f.rules})
		return
	case req.Method == http.MethodPost && req.URL.Path == base:
		var model loxiapi.LoadBalancerModel
		if err := json.NewDecoder(req.Body).Decode(&model); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// loxilb takes these path match modes only.
		switch model.Service.PathMatchMode {
		case "", "disabled", loxiapi.PathMatchModePrefix, loxiapi.PathMatchModeExact:
		default:
			http.Error(w, `{"code":422,"message":"path_match_mode in body should be one of [disabled prefix exact]"}`, http.StatusUnprocessableEntity)
			return
		}
		if f.refusing {
			http.Error(w, `{"code":422,"message":"refused"}`, http.StatusUnprocessableEntity)
			return
		}
		if s := model.Service; s.ForwardedFor {
			switch {
			case !slices.Contains(f.features, loxiapi.FeatureForwardedFor):
				// A build without the feature doesn't know the field.
				model.Service.ForwardedFor = false
			case s.Mode != 4 || s.Protocol != "tcp" || s.BackendProtocol != "http1":
				f.refusedForwardedFor = append(f.refusedForwardedFor, s.Name)
				http.Error(w, `{"code":400,"message":"Malformed arguments for API call","result":"forwarded_for"}`, http.StatusBadRequest)
				return
			}
		}
		// A client CA ID must name a stored CA, and comes alone.
		if fe := model.Service.MtlsFrontend; fe != nil && fe.ClientCaCertId != "" {
			stored, ok := f.certs[fe.ClientCaCertId]
			if !ok || stored.Usage != loxiapi.CertUsageCA || fe.ClientCaCertData != "" || fe.ClientCaPath != "" {
				http.Error(w, `{"code":400,"message":"Malformed arguments for API call","result":"client_ca_cert_id"}`, http.StatusBadRequest)
				return
			}
		}
		// loxilb lists a rule's client certificate check with require_client_cn always set,
		// false when the rule was posted without it.
		if fe := model.Service.MtlsFrontend; fe != nil && fe.RequireClientCn == nil {
			off := false
			fe.RequireClientCn = &off
		}
		for _, rule := range f.rules {
			if rule.Service.ExternalIP == model.Service.ExternalIP && rule.Service.Port == model.Service.Port &&
				rule.Service.Protocol == model.Service.Protocol && !sameRuleKey(rule.Service, model.Service) &&
				fakeClientCert(rule.Service.MtlsFrontend) != fakeClientCert(model.Service.MtlsFrontend) {
				f.mixedClientCerts = append(f.mixedClientCerts, fmt.Sprintf("%s %s%s next to %s %s%s",
					model.Service.Name, model.Service.Host, model.Service.PathPrefix, rule.Service.Name, rule.Service.Host, rule.Service.PathPrefix))
				http.Error(w, `{"code":400,"message":"Malformed arguments for API call"}`, http.StatusBadRequest)
				return
			}
		}
		// loxilb has one rule per address, port, protocol, host, path and path type. A rule
		// posted for one that exists replaces it, whatever its name.
		replaced := false
		for i := range f.rules {
			if sameRuleKey(f.rules[i].Service, model.Service) {
				f.rules[i] = model
				replaced = true
				break
			}
		}
		if !replaced {
			f.rules = append(f.rules, model)
		}
		if f.served == nil {
			f.served = map[string][]string{}
		}
		f.served[servedKey(model.Service)] = epStrings(model.Endpoints)
		f.ruleCreates++
	case req.Method == http.MethodDelete && strings.HasPrefix(req.URL.Path, base+"/name/"):
		name := strings.TrimPrefix(req.URL.Path, base+"/name/")
		kept := f.rules[:0]
		for _, rule := range f.rules {
			if rule.Service.Name != name {
				kept = append(kept, rule)
			} else {
				delete(f.served, servedKey(rule.Service))
			}
		}
		f.rules = kept
	default:
		http.Error(w, "unexpected request", http.StatusNotFound)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]string{"result": "Success"})
}

const certBase = "/netlox/v1/config/cert"

// serveCert serves /config/cert the way loxilb does: 201 with the ID for a created certificate,
// an empty 200 for a replaced one, 204 for a deleted one, an empty 404 for an unknown ID, and 409
// for an ID that exists.
func (f *fakeLoxilb) serveCert(w http.ResponseWriter, req *http.Request) {
	id := strings.TrimPrefix(strings.TrimPrefix(req.URL.Path, certBase), "/")
	fail := func(status int, result string) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": status, "message": http.StatusText(status), "result": result})
	}
	if f.certs == nil {
		f.certs = map[string]loxiapi.Cert{}
	}
	stored, exists := f.certs[id]

	switch req.Method {
	case http.MethodGet:
		if !exists {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		stored.KeyPem = ""
		_ = json.NewEncoder(w).Encode(stored)
	case http.MethodPost, http.MethodPut:
		var cert loxiapi.Cert
		if err := json.NewDecoder(req.Body).Decode(&cert); err != nil || cert.CertPem == "" {
			fail(http.StatusBadRequest, "cert: invalid body")
			return
		}
		if cert.Usage == loxiapi.CertUsageCA && cert.KeyPem != "" {
			fail(http.StatusBadRequest, "cert: a CA takes no key")
			return
		}
		if req.Method == http.MethodPost {
			if id != "" {
				fail(http.StatusMethodNotAllowed, "unexpected request")
				return
			}
			if _, ok := f.certs[cert.CertId]; ok {
				fail(http.StatusConflict, fmt.Sprintf("certId %q already exists", cert.CertId))
				return
			}
			f.certs[cert.CertId] = cert
			f.certPosts++
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{"certId": cert.CertId})
			return
		}
		if !exists {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		cert.CertId, cert.Usage = id, stored.Usage
		f.certs[id] = cert
		f.certPuts++
		if f.certPutFails {
			fail(http.StatusBadRequest, fmt.Sprintf("cert: certId %q is stored, but rules keep the previous material", id))
			return
		}
		w.Header().Del("Content-Type")
		w.WriteHeader(http.StatusOK)
	case http.MethodDelete:
		if !exists {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		for _, rule := range f.rules {
			if fe := rule.Service.MtlsFrontend; fe != nil && fe.ClientCaCertId == id {
				fail(http.StatusBadRequest, fmt.Sprintf("cert: certId %q is used by load-balancer rule %s", id, rule.Service.Name))
				return
			}
		}
		delete(f.certs, id)
		w.WriteHeader(http.StatusNoContent)
	default:
		fail(http.StatusMethodNotAllowed, "unexpected request")
	}
}

func sameRuleKey(a, b loxiapi.LoadBalancerService) bool {
	return a.ExternalIP == b.ExternalIP && a.Port == b.Port && a.Protocol == b.Protocol &&
		a.Host == b.Host && a.PathPrefix == b.PathPrefix && a.PathMatchMode == b.PathMatchMode
}

func servedKey(s loxiapi.LoadBalancerService) string {
	return fmt.Sprintf("%s|%d|%s|%s", s.ExternalIP, s.Port, s.Host, s.PathPrefix)
}

// unservedRules returns the rules whose requests loxilb doesn't send to the rule's endpoints.
func (f *fakeLoxilb) unservedRules() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []string{}
	for _, rule := range f.rules {
		if strings.Join(f.served[servedKey(rule.Service)], ",") != strings.Join(epStrings(rule.Endpoints), ",") {
			out = append(out, rule.Service.Name+" "+rule.Service.PathPrefix)
		}
	}
	return out
}

// serveSNI registers or removes an SNI certificate the way loxilb does. It returns the result
// text and the status that goes with it when loxilb answers failures with an error status.
func (f *fakeLoxilb) serveSNI(req *http.Request) (int, string) {
	var model loxiapi.SniCertModel
	if err := json.NewDecoder(req.Body).Decode(&model); err != nil || model.Hostname == "" {
		return http.StatusBadRequest, "Error: invalid request"
	}
	host := model.Hostname
	_, registered := f.sni[host]

	if req.Method == http.MethodDelete {
		if !registered {
			return http.StatusNotFound, "Error: Certificate for " + host + " not found"
		}
		delete(f.sni, host)
		return http.StatusOK, "Success"
	}

	if registered {
		if f.sniLoseOnConflict {
			delete(f.sni, host)
		}
		return http.StatusConflict, "Error: Certificate already registered for " + host
	}
	certData, err := os.ReadFile(filepath.Join(f.certDir, host, "server.crt"))
	if err != nil {
		return http.StatusBadRequest, "Error: Failed to load certificate for " + host
	}
	if f.sni == nil {
		f.sni = map[string]string{}
	}
	f.sni[host] = string(certData)
	f.sniRegistrations++
	return http.StatusOK, "Success"
}

func (f *fakeLoxilb) client(t *testing.T) *loxiapi.LoxiClient {
	t.Helper()
	u, err := url.Parse(f.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	rc, err := loxiapi.NewRESTClient(u, "netlox", "v1", f.srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	return &loxiapi.LoxiClient{RestClient: rc, Host: "10.0.0.1"}
}

func (f *fakeLoxilb) paths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []string{}
	for _, rule := range f.rules {
		out = append(out, rule.Service.PathPrefix)
	}
	return out
}

func testIngress(path string, generation int64) *netv1.Ingress {
	pathType := netv1.PathTypePrefix
	className := loxilbIngressClassName
	return &netv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNs, Name: "web", Generation: generation},
		Spec: netv1.IngressSpec{
			IngressClassName: &className,
			Rules: []netv1.IngressRule{{
				Host: "www.example.com",
				IngressRuleValue: netv1.IngressRuleValue{HTTP: &netv1.HTTPIngressRuleValue{
					Paths: []netv1.HTTPIngressPath{{
						Path:     path,
						PathType: &pathType,
						Backend: netv1.IngressBackend{Service: &netv1.IngressServiceBackend{
							Name: "web",
							Port: byNumber(80),
						}},
					}},
				}},
			}},
		},
	}
}

type testPod struct {
	r           *LoxilbIngressReconciler
	loxilb      *fakeLoxilb
	markKey     string
	conflictKey string
}

// newTestPods builds loxilb-ingress Pods that share one API server but each have their own loxilb.
func newTestPods(t *testing.T, names []string, objs ...client.Object) []testPod {
	t.Helper()
	shared := newTestReconciler(t, objs...)
	pods := make([]testPod, 0, len(names))
	for _, name := range names {
		key, err := ProgrammedAnnotationKey(name)
		if err != nil {
			t.Fatal(err)
		}
		conflictKey, err := ClientCertConflictAnnotationKey(name)
		if err != nil {
			t.Fatal(err)
		}
		lb := newFakeLoxilb(t)
		pods = append(pods, testPod{
			r: &LoxilbIngressReconciler{
				Client:        shared.Client,
				Scheme:        shared.Scheme,
				LoxiClient:    lb.client(t),
				ProgrammedKey: key,
				ConflictKey:   conflictKey,
			},
			loxilb:      lb,
			markKey:     key,
			conflictKey: conflictKey,
		})
	}
	return pods
}

var webReq = ctrl.Request{NamespacedName: types.NamespacedName{Namespace: testNs, Name: "web"}}

func getIngress(t *testing.T, c client.Client) *netv1.Ingress {
	t.Helper()
	ing := &netv1.Ingress{}
	if err := c.Get(context.Background(), webReq.NamespacedName, ing); err != nil {
		t.Fatal(err)
	}
	return ing
}

func assertMark(t *testing.T, ing *netv1.Ingress, key, want string) {
	t.Helper()
	got, ok := ing.Annotations[key]
	switch {
	case want == "" && ok:
		t.Errorf("%s = %q, want no mark", key, got)
	case want != "" && got != want:
		t.Errorf("%s = %q (present=%v), want %q", key, got, ok, want)
	}
}

// assertRetrying reconciles the web Ingress and checks that it is retried soon because some
// backends couldn't be installed.
func assertRetrying(t *testing.T, r *LoxilbIngressReconciler, ctx context.Context) {
	t.Helper()
	res, err := r.Reconcile(ctx, webReq)
	if err != nil {
		t.Fatalf("unexpected reconcile error: %v", err)
	}
	if res.RequeueAfter != backendRetryInterval {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, backendRetryInterval)
	}
}

func webBackend() []client.Object {
	return []client.Object{
		testService("web", corev1.ServicePort{Name: "http", Port: 80, TargetPort: intstr.FromInt32(8000)}),
		testSlice("web", "web-1", []slicePort{{name: strPtr("http"), port: 8000}}, "10.1.0.1"),
	}
}

func TestProgrammedReportPerPod(t *testing.T) {
	ctx := context.Background()
	pods := newTestPods(t, []string{"loxilb-ingress-aaaaa", "loxilb-ingress-bbbbb"},
		append(webBackend(), testIngress("/", 1))...)
	a, b := pods[0], pods[1]
	c := a.r.Client

	// Pod A installs: only A's mark appears, and only A's loxilb has the rule.
	if _, err := a.r.Reconcile(ctx, webReq); err != nil {
		t.Fatalf("pod A reconcile: %v", err)
	}
	ing := getIngress(t, c)
	assertMark(t, ing, a.markKey, "1")
	assertMark(t, ing, b.markKey, "")
	if got := b.loxilb.paths(); len(got) != 0 {
		t.Fatalf("pod B loxilb rules = %v, want none", got)
	}

	if _, err := b.r.Reconcile(ctx, webReq); err != nil {
		t.Fatalf("pod B reconcile: %v", err)
	}
	ing = getIngress(t, c)
	assertMark(t, ing, a.markKey, "1")
	assertMark(t, ing, b.markKey, "1")

	// The path changes and the generation goes up: each mark follows its own Pod's install.
	ing.Spec.Rules[0].HTTP.Paths[0].Path = "/v2"
	ing.Generation = 2
	if err := c.Update(ctx, ing); err != nil {
		t.Fatal(err)
	}

	if _, err := a.r.Reconcile(ctx, webReq); err != nil {
		t.Fatalf("pod A reconcile after update: %v", err)
	}
	ing = getIngress(t, c)
	assertMark(t, ing, a.markKey, "2")
	assertMark(t, ing, b.markKey, "1")
	if got := a.loxilb.paths(); len(got) != 1 || got[0] != "/v2" {
		t.Fatalf("pod A loxilb paths = %v, want [/v2]", got)
	}
	if got := b.loxilb.paths(); len(got) != 1 || got[0] != "/" {
		t.Fatalf("pod B loxilb paths = %v, want [/]", got)
	}

	if _, err := b.r.Reconcile(ctx, webReq); err != nil {
		t.Fatalf("pod B reconcile after update: %v", err)
	}
	ing = getIngress(t, c)
	assertMark(t, ing, a.markKey, "2")
	assertMark(t, ing, b.markKey, "2")
}

func TestProgrammedReportNotWrittenWithoutEndpoints(t *testing.T) {
	ctx := context.Background()
	pods := newTestPods(t, []string{"loxilb-ingress-aaaaa"},
		testService("web", corev1.ServicePort{Name: "http", Port: 80, TargetPort: intstr.FromInt32(8000)}),
		testIngress("/", 1),
	)
	a := pods[0]

	assertRetrying(t, a.r, ctx)
	assertMark(t, getIngress(t, a.r.Client), a.markKey, "")
}

func TestProgrammedReportClearedWhenRulesAreDropped(t *testing.T) {
	ctx := context.Background()
	slice := testSlice("web", "web-1", []slicePort{{name: strPtr("http"), port: 8000}}, "10.1.0.1")
	pods := newTestPods(t, []string{"loxilb-ingress-aaaaa"},
		testService("web", corev1.ServicePort{Name: "http", Port: 80, TargetPort: intstr.FromInt32(8000)}),
		slice,
		testIngress("/", 1),
	)
	a := pods[0]
	c := a.r.Client

	if _, err := a.r.Reconcile(ctx, webReq); err != nil {
		t.Fatal(err)
	}
	assertMark(t, getIngress(t, c), a.markKey, "1")

	// The endpoints go away: the rules are removed, and so is the mark, although the generation is unchanged.
	if err := c.Delete(ctx, slice); err != nil {
		t.Fatal(err)
	}
	assertRetrying(t, a.r, ctx)
	assertMark(t, getIngress(t, c), a.markKey, "")
	if got := a.loxilb.paths(); len(got) != 0 {
		t.Fatalf("loxilb rules = %v, want none", got)
	}
}

func TestProgrammedReportDisabledWithoutKey(t *testing.T) {
	ctx := context.Background()
	pods := newTestPods(t, []string{"loxilb-ingress-aaaaa"}, append(webBackend(), testIngress("/", 1))...)
	a := pods[0]
	a.r.ProgrammedKey = ""

	if _, err := a.r.Reconcile(ctx, webReq); err != nil {
		t.Fatal(err)
	}
	for k := range getIngress(t, a.r.Client).Annotations {
		if isProgrammedAnnotation(k) {
			t.Fatalf("unexpected mark %s", k)
		}
	}
}

func TestClearPodReports(t *testing.T) {
	ctx := context.Background()
	own, _ := ProgrammedAnnotationKey("loxilb-ingress-aaaaa")
	ownConflict, _ := ClientCertConflictAnnotationKey("loxilb-ingress-aaaaa")
	other, _ := ProgrammedAnnotationKey("loxilb-ingress-bbbbb")
	otherConflict, _ := ClientCertConflictAnnotationKey("loxilb-ingress-bbbbb")
	report := `{"generation":3,"owner":"default/secure","differ":["mode"],"paths":1}`

	marked := testIngress("/", 3)
	marked.Annotations = map[string]string{own: "3", other: "3", "loxilb.io/epselect": "rr"}
	reported := testIngress("/", 3)
	reported.Name = "reported"
	reported.Annotations = map[string]string{ownConflict: report, otherConflict: report}
	unmarked := testIngress("/", 1)
	unmarked.Name = "other"
	unmarked.Annotations = map[string]string{other: "1"}

	r := newTestReconciler(t, marked, reported, unmarked)
	if err := ClearPodReports(ctx, r.Client, r.Client, own, ownConflict); err != nil {
		t.Fatal(err)
	}

	got := &netv1.Ingress{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(marked), got); err != nil {
		t.Fatal(err)
	}
	assertMark(t, got, own, "")
	assertMark(t, got, other, "3")
	if got.Annotations["loxilb.io/epselect"] != "rr" {
		t.Errorf("other annotations changed: %v", got.Annotations)
	}

	if err := r.Get(ctx, client.ObjectKeyFromObject(reported), got); err != nil {
		t.Fatal(err)
	}
	assertMark(t, got, ownConflict, "")
	assertMark(t, got, otherConflict, report)

	if err := r.Get(ctx, client.ObjectKeyFromObject(unmarked), got); err != nil {
		t.Fatal(err)
	}
	assertMark(t, got, other, "1")
}

func TestProgrammedAnnotationKey(t *testing.T) {
	key, err := ProgrammedAnnotationKey("loxilb-ingress-x7k2p")
	if err != nil || key != "loxilb.io/programmed.loxilb-ingress-x7k2p" {
		t.Fatalf("key = %q, err = %v", key, err)
	}

	// The part after "loxilb.io/" is limited to 63 characters.
	if _, err := ProgrammedAnnotationKey(strings.Repeat("a", 53)); err == nil {
		t.Fatal("expected error for a Pod name that does not fit")
	}
}

func TestOnlyOthersMarksChanged(t *testing.T) {
	own, _ := ProgrammedAnnotationKey("loxilb-ingress-aaaaa")
	ownConflict, _ := ClientCertConflictAnnotationKey("loxilb-ingress-aaaaa")
	other, _ := ProgrammedAnnotationKey("loxilb-ingress-bbbbb")
	otherConflict, _ := ClientCertConflictAnnotationKey("loxilb-ingress-bbbbb")
	report := `{"generation":2,"owner":"default/secure","differ":["mode"],"paths":1}`

	base := func() *netv1.Ingress {
		ing := testIngress("/", 2)
		ing.ResourceVersion = "10"
		ing.Annotations = map[string]string{"loxilb.io/epselect": "rr", own: "2"}
		return ing
	}

	tests := []struct {
		name   string
		mutate func(*netv1.Ingress)
		want   bool
	}{
		{"other Pod's mark added", func(i *netv1.Ingress) { i.Annotations[other] = "2" }, true},
		{"own mark changed by someone else to another generation", func(i *netv1.Ingress) {
			i.Annotations[own] = "1"
		}, false},
		{"own mark removed by someone else", func(i *netv1.Ingress) { delete(i.Annotations, own) }, false},
		{"other annotation changed with a mark", func(i *netv1.Ingress) {
			i.Annotations[other] = "2"
			i.Annotations["loxilb.io/epselect"] = "hash"
		}, false},
		{"spec changed with a mark", func(i *netv1.Ingress) {
			i.Annotations[other] = "2"
			i.Spec.Rules[0].HTTP.Paths[0].Path = "/v2"
		}, false},
		{"nothing changed (resync)", func(i *netv1.Ingress) {}, false},
		{"other Pod's conflict report added", func(i *netv1.Ingress) { i.Annotations[otherConflict] = report }, true},
		{"other Pod's mark and conflict report added", func(i *netv1.Ingress) {
			i.Annotations[other] = "2"
			i.Annotations[otherConflict] = report
		}, true},
		// This Pod's own report, whether it wrote it or someone else did, so that a report the cache
		// didn't show yet is removed if the conflict is over.
		{"own conflict report written", func(i *netv1.Ingress) { i.Annotations[ownConflict] = report }, false},
		{"other annotation changed with a conflict report", func(i *netv1.Ingress) {
			i.Annotations[otherConflict] = report
			i.Annotations["loxilb.io/epselect"] = "hash"
		}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldIng, newIng := base(), base()
			newIng.ResourceVersion = "11"
			tt.mutate(newIng)
			if got := onlyOthersMarksChanged(oldIng, newIng, own, ownConflict); got != tt.want {
				t.Fatalf("onlyOthersMarksChanged = %v, want %v", got, tt.want)
			}
		})
	}

	// This Pod's own patch: the mark moves to the current generation.
	oldIng, newIng := base(), base()
	oldIng.Annotations[own] = "1"
	newIng.ResourceVersion = "11"
	if !onlyOthersMarksChanged(oldIng, newIng, own, ownConflict) {
		t.Fatal("own patch to the current generation should not trigger a reconcile")
	}

	// Another Pod removes its report.
	oldIng, newIng = base(), base()
	oldIng.Annotations[otherConflict] = report
	newIng.ResourceVersion = "11"
	if !onlyOthersMarksChanged(oldIng, newIng, own, ownConflict) {
		t.Fatal("another Pod's conflict report going away should not trigger a reconcile")
	}

	// Someone else removes or changes this Pod's conflict report: it is written again.
	for name, mutate := range map[string]func(*netv1.Ingress){
		"removed": func(i *netv1.Ingress) { delete(i.Annotations, ownConflict) },
		"changed": func(i *netv1.Ingress) { i.Annotations[ownConflict] = `{}` },
	} {
		oldIng, newIng := base(), base()
		oldIng.Annotations[ownConflict] = report
		newIng.Annotations[ownConflict] = report
		newIng.ResourceVersion = "11"
		mutate(newIng)
		if onlyOthersMarksChanged(oldIng, newIng, own, ownConflict) {
			t.Fatalf("own conflict report %s by someone else should trigger a reconcile", name)
		}
	}
}

func TestCreateDirectLoxiModelListUsesEndpointSlicePorts(t *testing.T) {
	ingress := testIngress("/", 1)
	ingress.Annotations = map[string]string{"loxilb.io/direct-loadbalance-service": "web"}

	r := newTestReconciler(t,
		testService("web",
			corev1.ServicePort{Name: "http", Port: 80, TargetPort: intstr.FromString("web")},
			corev1.ServicePort{Name: "dns", Port: 53, Protocol: corev1.ProtocolUDP, TargetPort: intstr.FromInt32(5353)},
		),
		testSlice("web", "web-1", []slicePort{
			{name: strPtr("http"), port: 8000},
			{name: strPtr("dns"), port: 5353, protocol: corev1.ProtocolUDP},
		}, "10.1.0.1"),
	)

	models, skipped, err := r.createDirectLoxiModelList(context.Background(), ingress)
	if err != nil || len(skipped) != 0 {
		t.Fatalf("unexpected error: %v, skipped: %v", err, skipped)
	}
	if len(models) != 2 {
		t.Fatalf("models = %d, want 2", len(models))
	}
	if models[0].Service.Port != 80 || models[1].Service.Port != 53 {
		t.Fatalf("frontend ports = %d, %d, want 80, 53", models[0].Service.Port, models[1].Service.Port)
	}
	assertEndpoints(t, models[0].Endpoints, "10.1.0.1:8000")
	assertEndpoints(t, models[1].Endpoints, "10.1.0.1:5353")
}
