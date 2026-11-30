/*
 * Copyright (c) 2024 NetLOX Inc
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at:
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package managers

// Paths asked for more than once
//
// A Pod puts the HTTP rules of every Ingress on port 80 and the HTTPS rules on port 443, and loxilb
// keeps the endpoints of a port by host and path. The path type isn't part of that: an Exact and a
// Prefix rule for the same host and path share the endpoints and the match mode of the one
// installed last, and removing either leaves the other without any. A rule installed again
// replaces the one that exists. So two Ingresses with the same host and path took the path from
// each other on every reconcile, and an Ingress that listed a path twice kept only one of the two
// rules and installed its rules again on every reconcile.
//
// So a host and path on a port goes to one backend: that of the oldest Ingress that asks for it.
// Within an Ingress it goes to a Prefix path rather than an Exact one, and otherwise to the path
// listed first. A path left out for another backend says so in a Warning event. An Ingress that
// leaves a path to another Ingress doesn't report as programmed, and is reconciled again when the
// owner changes or goes away.

import (
	"context"
	"fmt"
	"sort"
	"strings"

	loxiapi "github.com/loxilb-io/kube-loxilb/pkg/api"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"loxilb.io/loxilb-ingress-manager/pkg"
)

const pathConflictReason = "PathConflict"

// rulePath is what loxilb keeps the endpoints of a Pod's HTTP and HTTPS rules by.
type rulePath struct {
	port uint16
	host string
	path string
}

func (p rulePath) String() string {
	return fmt.Sprintf("%s%s on port %d", p.host, p.path, p.port)
}

func rulePathOf(service loxiapi.LoadBalancerService) rulePath {
	return rulePath{port: service.Port, host: service.Host, path: service.PathPrefix}
}

// loxilbPath returns the path and the match mode of the rule for an Ingress path.
//
// loxilb looks a prefix rule up by cutting the request path back one segment at a time, so a
// prefix that ends in "/" is found only for a request of that very path. A Prefix path of an
// Ingress matches with and without the "/" at its end, so it is sent without. loxilb has no mode
// for ImplementationSpecific and refuses the rule: such a path is served as a Prefix path. Only
// that type may have no path, which matches every request.
func loxilbPath(path netv1.HTTPIngressPath) (string, loxiapi.PathMatchModeType) {
	if path.PathType != nil && *path.PathType == netv1.PathTypeExact {
		return path.Path, loxiapi.PathMatchModeExact
	}

	prefix := strings.TrimRight(path.Path, "/")
	if prefix == "" {
		prefix = "/"
	}
	return prefix, loxiapi.PathMatchModePrefix
}

// listedPath is a path of an Ingress with the rule it asks for.
type listedPath struct {
	host    string
	path    netv1.HTTPIngressPath
	service loxiapi.LoadBalancerService
}

func (lp listedPath) String() string {
	pathType := netv1.PathTypePrefix
	if lp.path.PathType != nil {
		pathType = *lp.path.PathType
	}
	return fmt.Sprintf("the %s path to the Service %s", pathType, lp.path.Backend.Service.Name)
}

// chosenPaths returns, for every host and path the paths of an Ingress ask for, the index of the
// path that gets it. A path matched as a prefix gets it rather than an exact one: it gets the
// requests of the exact path as well, so no request of the Ingress is left without a backend, and
// it is what was served before, when both rules were sent and the prefix one last. Otherwise the
// path listed first gets it.
func chosenPaths(listed []listedPath) map[rulePath]int {
	chosen := make(map[rulePath]int)
	for i, lp := range listed {
		asked := rulePathOf(lp.service)
		first, again := chosen[asked]
		if !again || (listed[first].service.PathMatchMode == loxiapi.PathMatchModeExact && lp.service.PathMatchMode == loxiapi.PathMatchModePrefix) {
			chosen[asked] = i
		}
	}
	return chosen
}

// pathConflictError is the reason a path is left out: its host and path go to another backend,
// that of an older Ingress or of another path of the same Ingress.
type pathConflictError struct {
	path  rulePath
	owner types.NamespacedName
	// used is set when the owner is the Ingress itself: the path of the Ingress that is used.
	used string
}

func (e *pathConflictError) Error() string {
	if e.used != "" {
		return fmt.Sprintf("%s has more than one backend in this Ingress: %s is used", e.path, e.used)
	}
	return fmt.Sprintf("%s is served by the older Ingress %s", e.path, e.owner)
}

// splitPathConflicts separates the paths left out for another path from the rest.
func splitPathConflicts(skipped []error) (conflicts []*pathConflictError, others []error) {
	for _, err := range skipped {
		if conflict, ok := err.(*pathConflictError); ok {
			conflicts = append(conflicts, conflict)
		} else {
			others = append(others, err)
		}
	}
	return conflicts, others
}

// servedByAnotherIngress reports whether one of the paths was left to another Ingress.
func servedByAnotherIngress(conflicts []*pathConflictError) bool {
	for _, conflict := range conflicts {
		if conflict.used == "" {
			return true
		}
	}
	return false
}

// ingressRulePaths returns the hosts and paths the Ingress asks for, one for each of its paths. It
// follows createLoxiModelList without reading Secrets or endpoints: a path counts whether or not
// its backend is ready.
func (r *LoxilbIngressReconciler) ingressRulePaths(ingress *netv1.Ingress) []rulePath {
	if _, direct := ingress.Annotations[pkg.DirectLBServiceAnnotation]; direct {
		return nil
	}

	// With mTLS, every rule of the Ingress is an HTTPS rule.
	mtls := ingress.Annotations[mtlsBackendVerifyAnnotation] == "true"
	if mode := ingress.Annotations[mtlsFrontendModeAnnotation]; mode != "" && mode != "disabled" {
		mtls = true
	}

	paths := make([]rulePath, 0)
	for _, rule := range ingress.Spec.Rules {
		if rule.HTTP == nil {
			continue
		}
		port := uint16(80)
		if mtls || r.checkTLSHost(rule.Host, ingress.Spec.TLS) {
			port = 443
		}
		for _, path := range rule.HTTP.Paths {
			if path.Backend.Service == nil {
				continue
			}
			prefix, _ := loxilbPath(path)
			paths = append(paths, rulePath{port: port, host: rule.Host, path: prefix})
		}
	}

	return paths
}

// rulePathOwners maps every host and path the loxilb Ingresses ask for to the Ingress that gets
// it: the oldest one, in the order used for shared TLS hosts.
func (r *LoxilbIngressReconciler) rulePathOwners(ctx context.Context) (map[rulePath]types.NamespacedName, error) {
	ingresses := &netv1.IngressList{}
	if err := r.List(ctx, ingresses); err != nil {
		return nil, fmt.Errorf("failed to list Ingresses for path owners: %w", err)
	}

	items := ingresses.Items
	sort.Slice(items, func(i, j int) bool { return olderIngress(&items[i], &items[j]) })

	owners := make(map[rulePath]types.NamespacedName)
	for i := range items {
		ing := &items[i]
		if !isLoxilbIngress(ing) {
			continue
		}
		for _, path := range r.ingressRulePaths(ing) {
			if _, taken := owners[path]; !taken {
				owners[path] = client.ObjectKeyFromObject(ing)
			}
		}
	}

	return owners, nil
}

// reportPathConflicts tells the user which paths of the Ingress are left out for another path.
func (r *LoxilbIngressReconciler) reportPathConflicts(ctx context.Context, ingress *netv1.Ingress, conflicts []*pathConflictError) {
	logger := log.FromContext(ctx)
	for _, conflict := range conflicts {
		if conflict.used != "" {
			logger.Info("leaving out a path the Ingress lists with another backend", "Ingress", client.ObjectKeyFromObject(ingress),
				"path", conflict.path.String(), "used", conflict.used)
		} else {
			logger.Info("leaving out a path that an older Ingress serves", "Ingress", client.ObjectKeyFromObject(ingress),
				"path", conflict.path.String(), "owner", conflict.owner)
		}
		if r.Recorder != nil {
			r.Recorder.Event(ingress, corev1.EventTypeWarning, pathConflictReason, conflict.Error())
		}
	}
}

// pathInUseError is the reason a path waits: loxilb still has a rule of the other path type for its
// host and path, under another name.
type pathInUseError struct {
	path rulePath
	rule string
}

func (e *pathInUseError) Error() string {
	return fmt.Sprintf("%s waits for the rule %s to be removed, which has another path type", e.path, e.rule)
}

// splitPathsInUse separates the rules that have to wait from those that can be installed. installed
// are all the rules of loxilb, own the names of the rules of the Ingress the models are for.
//
// An Ingress that has just got a host and path may find the rule of the Ingress that had it before
// still there. With the same path type its rule replaces that one. With the other path type both
// rules stand, and when the other Ingress removes its own, the endpoints of the path go with it
// while the rule of this Ingress still looks installed. So the path waits until that rule is gone,
// and the Ingress isn't reported as programmed meanwhile.
func splitPathsInUse(installed []loxiapi.LoadBalancerModel, own map[string]struct{}, models []loxiapi.LoadBalancerModel) (ready []loxiapi.LoadBalancerModel, waiting []error) {
	ready = make([]loxiapi.LoadBalancerModel, 0, len(models))
	for _, model := range models {
		inUseBy := ""
		for _, rule := range installed {
			if _, mine := own[rule.Service.Name]; mine {
				continue
			}
			if rule.Service.ExternalIP == model.Service.ExternalIP && rulePathOf(rule.Service) == rulePathOf(model.Service) &&
				rule.Service.PathMatchMode != model.Service.PathMatchMode {
				inUseBy = rule.Service.Name
				break
			}
		}
		if inUseBy != "" {
			waiting = append(waiting, &pathInUseError{path: rulePathOf(model.Service), rule: inUseBy})
			continue
		}
		ready = append(ready, model)
	}
	return ready, waiting
}

// ingressesSharingRulePaths maps a changed Ingress to the other Ingresses that ask for one of its
// hosts and paths, because the change may give them a path or take one from them.
func (r *LoxilbIngressReconciler) ingressesSharingRulePaths(ctx context.Context, obj client.Object) []reconcile.Request {
	changed, ok := obj.(*netv1.Ingress)
	if !ok {
		return nil
	}

	// The paths count also when the Ingress has left the loxilb class: the others can have them now.
	wanted := make(map[rulePath]struct{})
	for _, path := range r.ingressRulePaths(changed) {
		wanted[path] = struct{}{}
	}
	if len(wanted) == 0 {
		return nil
	}

	ingressList := &netv1.IngressList{}
	if err := r.List(ctx, ingressList); err != nil {
		log.FromContext(ctx).Error(err, "failed to list Ingresses for an Ingress change", "Ingress", client.ObjectKeyFromObject(changed))
		return nil
	}

	requests := []reconcile.Request{}
	for i := range ingressList.Items {
		ing := &ingressList.Items[i]
		if !isLoxilbIngress(ing) || client.ObjectKeyFromObject(ing) == client.ObjectKeyFromObject(changed) {
			continue
		}
		for _, path := range r.ingressRulePaths(ing) {
			if _, shared := wanted[path]; shared {
				requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(ing)})
				break
			}
		}
	}

	return requests
}
