/*
 * Copyright (c) 2026 NetLOX Inc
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

// Client certificate setting of port 443
//
// A Pod puts the HTTPS rules of every Ingress on port 443, and loxilb verifies client
// certificates the same way for all the rules of an address and port. So the rules there have to
// agree on the client certificate setting (loxilb.io/mtls-frontend-*: mode, client CA and CN
// check), and loxilb refuses a rule that doesn't. Left to loxilb, which Ingress gets in would
// depend on the order in which a Pod installs them. So:
//
//   - Port 443 follows the setting of the oldest Ingress with HTTPS paths (by creation time, then
//     namespace and name), as for shared hosts and paths. An Ingress whose setting can't be read
//     installs nothing and isn't counted.
//   - An Ingress with another setting leaves out its HTTPS paths. It gets a ClientCertConflict
//     Warning event, isn't reported as programmed, and is reconciled again when the Ingress the
//     port follows changes or goes away. Its HTTP paths are installed.
//   - The setting of the port changes only once no rule with the old one is left there. While
//     loxilb has a rule of another Ingress with another setting on the port, the HTTPS rules of
//     an Ingress wait, and its own rules there are removed. This is what happens when the setting
//     of the Ingress the port follows changes, or the client CA in a Secret that several Ingresses
//     share. The HTTPS paths of those Ingresses aren't served meanwhile: the Ingresses that wait
//     are tried again after 5 seconds.
//   - When loxilb keeps the client CA in its certificate store (see clientca.go), the rules name it
//     by ID, so a new CA doesn't change their setting: the stored CA is replaced instead, and the
//     rules stay. Only a new mode or CN check waits as above.

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"sort"
	"strings"

	loxiapi "github.com/loxilb-io/kube-loxilb/pkg/api"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	// httpsPort is the port of the HTTPS rules of a Pod.
	httpsPort uint16 = 443

	clientCertConflictReason = "ClientCertConflict"
)

// clientCertPolicy is the client certificate setting of a rule, as loxilb compares it between the
// rules of a port.
type clientCertPolicy struct {
	// mode is "optional" or "required", or empty when no client certificate is asked for. The
	// other fields are set only with a mode.
	mode string
	// ca is the client CA: a certificate ID, a CA file, or the bundle without the spaces around it.
	ca        string
	requireCN bool
	// cnPattern is set only with requireCN.
	cnPattern string
}

// clientCertPolicyOf returns the setting of a rule's mtls_frontend. Without one, or with the mode
// empty or disabled, no client certificate is asked for, whatever else is set.
func clientCertPolicyOf(f *loxiapi.MtlsFrontend) clientCertPolicy {
	if f == nil || f.ClientCertMode == nil || *f.ClientCertMode == "" || *f.ClientCertMode == "disabled" {
		return clientCertPolicy{}
	}

	p := clientCertPolicy{mode: *f.ClientCertMode, requireCN: boolValue(f.RequireClientCn)}
	if p.requireCN {
		p.cnPattern = f.ClientCnPattern
	}
	if f.ClientCaCertId != "" {
		// loxilb takes the ID alone, and compares IDs, not what they hold: a new bundle under the ID
		// goes to every rule that names it (see clientca.go).
		p.ca = "cert " + f.ClientCaCertId
	} else if f.ClientCaPath != "" {
		// loxilb uses the file when both are given.
		p.ca = "file " + f.ClientCaPath
	} else if bundle, err := base64.StdEncoding.DecodeString(strings.TrimSpace(f.ClientCaCertData)); err == nil {
		// loxilb tells bundles apart by what they decode to, so other line breaks in the base64
		// text, or spaces around the PEM, don't make another CA.
		p.ca = "bundle " + string(bytes.TrimSpace(bundle))
	} else {
		p.ca = "data " + f.ClientCaCertData
	}
	return p
}

// differences names what other asks for otherwise than p.
func (p clientCertPolicy) differences(other clientCertPolicy) []string {
	var diff []string
	if p.mode != other.mode {
		diff = append(diff, "mode")
		if p.mode == "" || other.mode == "" {
			return diff
		}
	}
	if p.ca != other.ca {
		diff = append(diff, "client CA")
	}
	if p.requireCN != other.requireCN || p.cnPattern != other.cnPattern {
		diff = append(diff, "CN check")
	}
	return diff
}

// hasHTTPSPaths reports whether the loxilb Ingress has paths that go to port 443 and carry the
// client certificate setting there. An Ingress with loxilb.io/mtls-backend-verify isn't counted:
// loxilb refuses its rules, as it no longer takes backend certificates by path, so its setting
// decides nothing.
func (r *LoxilbIngressReconciler) hasHTTPSPaths(ingress *netv1.Ingress) bool {
	if !isLoxilbIngress(ingress) || ingress.Annotations[mtlsBackendVerifyAnnotation] == "true" {
		return false
	}
	for _, path := range r.ingressRulePaths(ingress) {
		if path.port == httpsPort {
			return true
		}
	}
	return false
}

// portClientCert is the client certificate setting port 443 follows, and the Ingress it is from.
type portClientCert struct {
	owner  *netv1.Ingress
	policy clientCertPolicy
}

// httpsIngresses returns the loxilb Ingresses with HTTPS paths, oldest first.
func (r *LoxilbIngressReconciler) httpsIngresses(ctx context.Context) ([]*netv1.Ingress, error) {
	ingresses := &netv1.IngressList{}
	if err := r.List(ctx, ingresses); err != nil {
		return nil, fmt.Errorf("failed to list Ingresses for the client certificate setting of port %d: %w", httpsPort, err)
	}

	out := make([]*netv1.Ingress, 0)
	for i := range ingresses.Items {
		if ing := &ingresses.Items[i]; r.hasHTTPSPaths(ing) {
			out = append(out, ing)
		}
	}
	sort.Slice(out, func(i, j int) bool { return olderIngress(out[i], out[j]) })
	return out, nil
}

// portClientCertOf returns the setting port 443 follows: that of the first of the Ingresses,
// which are oldest first, whose setting can be read. Nil when there is none.
func (r *LoxilbIngressReconciler) portClientCertOf(ctx context.Context, ingresses []*netv1.Ingress) *portClientCert {
	for _, ing := range ingresses {
		frontend, err := r.getMtlsFrontendConfig(ctx, ing)
		if err != nil {
			// The Ingress installs no rules (see createLoxiModelList).
			continue
		}
		return &portClientCert{owner: ing, policy: clientCertPolicyOf(frontend)}
	}
	return nil
}

// portClientCert returns the client certificate setting port 443 follows, or nil when no
// Ingress has HTTPS paths.
func (r *LoxilbIngressReconciler) portClientCert(ctx context.Context) (*portClientCert, error) {
	ingresses, err := r.httpsIngresses(ctx)
	if err != nil {
		return nil, err
	}
	return r.portClientCertOf(ctx, ingresses), nil
}

// clientCertConflictError is the reason the HTTPS paths of an Ingress are left out: the Ingress
// asks for another client certificate setting than the one port 443 follows.
type clientCertConflictError struct {
	owner client.ObjectKey
	// differ names what the Ingress asks for otherwise.
	differ []string
	// paths counts the paths left out.
	paths int
}

func (e *clientCertConflictError) Error() string {
	return fmt.Sprintf("%d HTTPS path(s) not installed: the Ingresses on port %d share the client certificate setting of the older Ingress %s, and this Ingress has a different %s",
		e.paths, httpsPort, e.owner, strings.Join(e.differ, " and "))
}

// splitClientCertConflict takes the client certificate conflict out of the paths left out.
func splitClientCertConflict(skipped []error) (conflict *clientCertConflictError, others []error) {
	for _, err := range skipped {
		if c, ok := err.(*clientCertConflictError); ok {
			conflict = c
		} else {
			others = append(others, err)
		}
	}
	return conflict, others
}

// reportClientCertConflict tells the user that the HTTPS paths of the Ingress are left out.
func (r *LoxilbIngressReconciler) reportClientCertConflict(ctx context.Context, ingress *netv1.Ingress, conflict *clientCertConflictError) {
	if conflict == nil {
		return
	}
	log.FromContext(ctx).Info("leaving out HTTPS paths whose client certificate setting differs from that of port 443",
		"Ingress", client.ObjectKeyFromObject(ingress), "paths", conflict.paths, "owner", conflict.owner,
		"differ", strings.Join(conflict.differ, ", "))
	if r.Recorder != nil {
		r.Recorder.Event(ingress, corev1.EventTypeWarning, clientCertConflictReason, conflict.Error())
	}
}

// clientCertInUseError is the reason the rules of an Ingress on a port wait: loxilb still has a
// rule of another Ingress with another client certificate setting there.
type clientCertInUseError struct {
	port uint16
	rule string
	// paths counts the paths that wait.
	paths int
}

func (e *clientCertInUseError) Error() string {
	return fmt.Sprintf("%d path(s) on port %d wait for the rule %s to be removed, which has another client certificate setting",
		e.paths, e.port, e.rule)
}

// splitClientCertsInUse separates the rules that have to wait from those that can be installed.
// installed are all the rules of loxilb, own the names of the rules of the Ingress the models are
// for.
//
// A rule waits while loxilb has a rule of another name with another client certificate setting on
// its address, port and protocol. The rule isn't installed, so syncRules removes the rule of the
// Ingress there, if any. When the setting of several Ingresses on the port changes at once, as
// when they share the Secret of a new client CA, each would otherwise wait for the others.
func splitClientCertsInUse(installed []loxiapi.LoadBalancerModel, own map[string]struct{}, models []loxiapi.LoadBalancerModel) (ready []loxiapi.LoadBalancerModel, waiting []error) {
	ready = make([]loxiapi.LoadBalancerModel, 0, len(models))
	byPort := make(map[uint16]*clientCertInUseError)
	for _, model := range models {
		want := clientCertPolicyOf(model.Service.MtlsFrontend)
		inUseBy := ""
		for _, rule := range installed {
			if _, mine := own[rule.Service.Name]; mine {
				continue
			}
			if rule.Service.ExternalIP == model.Service.ExternalIP && rule.Service.Port == model.Service.Port &&
				rule.Service.Protocol == model.Service.Protocol &&
				len(want.differences(clientCertPolicyOf(rule.Service.MtlsFrontend))) > 0 {
				inUseBy = rule.Service.Name
				break
			}
		}
		if inUseBy == "" {
			ready = append(ready, model)
			continue
		}
		port := model.Service.Port
		if byPort[port] == nil {
			byPort[port] = &clientCertInUseError{port: port, rule: inUseBy}
			waiting = append(waiting, byPort[port])
		}
		byPort[port].paths++
	}
	return ready, waiting
}

// ingressesSharingPortClientCert maps a changed Ingress to the other Ingresses with HTTPS paths
// when the change may change the setting port 443 follows: when the Ingress is the one the port
// follows, or older than it, so that it may have been the one before. The change of a newer
// Ingress concerns that Ingress only.
func (r *LoxilbIngressReconciler) ingressesSharingPortClientCert(ctx context.Context, obj client.Object) []reconcile.Request {
	changed, ok := obj.(*netv1.Ingress)
	if !ok || !r.hasHTTPSPaths(changed) {
		return nil
	}

	ingresses, err := r.httpsIngresses(ctx)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to list Ingresses for an Ingress change", "Ingress", client.ObjectKeyFromObject(changed))
		return nil
	}
	if port := r.portClientCertOf(ctx, ingresses); port != nil && olderIngress(port.owner, changed) {
		return nil
	}

	return requestsExcept(ingresses, client.ObjectKeyFromObject(changed))
}

// ingressesSharingPortClientCertOfSecret maps a changed Secret to the Ingresses with HTTPS paths
// when it holds the client CA of an Ingress whose setting the port may follow (see
// ingressesSharingPortClientCert).
func (r *LoxilbIngressReconciler) ingressesSharingPortClientCertOfSecret(ctx context.Context, obj client.Object) []reconcile.Request {
	secret, ok := obj.(*corev1.Secret)
	if !ok {
		return nil
	}

	// Most Secrets are no client CA: look in their namespace before listing every Ingress.
	inNamespace := &netv1.IngressList{}
	if err := r.List(ctx, inNamespace, client.InNamespace(secret.Namespace)); err != nil {
		log.FromContext(ctx).Error(err, "failed to list Ingresses for a Secret change", "Secret", client.ObjectKeyFromObject(secret))
		return nil
	}
	users := make([]*netv1.Ingress, 0)
	for i := range inNamespace.Items {
		ing := &inNamespace.Items[i]
		if ing.Annotations[mtlsFrontendSecretAnnotation] == secret.Name && r.hasHTTPSPaths(ing) {
			users = append(users, ing)
		}
	}
	if len(users) == 0 {
		return nil
	}

	ingresses, err := r.httpsIngresses(ctx)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to list Ingresses for a Secret change", "Secret", client.ObjectKeyFromObject(secret))
		return nil
	}
	port := r.portClientCertOf(ctx, ingresses)
	for _, ing := range users {
		if port == nil || !olderIngress(port.owner, ing) {
			return requestsExcept(ingresses, client.ObjectKey{})
		}
	}
	return nil
}

// requestsExcept returns a request for each of the Ingresses but skip.
func requestsExcept(ingresses []*netv1.Ingress, skip client.ObjectKey) []reconcile.Request {
	requests := []reconcile.Request{}
	for _, ing := range ingresses {
		if key := client.ObjectKeyFromObject(ing); key != skip {
			requests = append(requests, reconcile.Request{NamespacedName: key})
		}
	}
	return requests
}
