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

// Client CA of port 443 in loxilb's certificate store
//
// loxilb builds that list the frontend_client_ca_cert_id capability take the client CA of a rule
// by certificate ID: the bundle is stored once under /config/cert/<ID> with usage "ca", the rules
// name the ID in mtls_frontend.client_ca_cert_id, and a PUT of the ID replaces the bundle on every
// listener whose rules name it. A Pod keeps one ID for port 443, clientCACertID. It holds the client
// CA of the Ingress the port follows (see clientcertpolicy.go), which is that of every Ingress whose
// HTTPS rules are installed there. So:
//
//   - A new client CA in the Secret of the Ingress the port follows, or in one the Ingresses on the
//     port share, is one PUT. The rules stay, so their paths stay served.
//   - The bundle is replaced only while every rule that names the ID belongs to an Ingress with the
//     new CA. The Ingresses with another CA leave out their HTTPS paths (ClientCertConflict); until
//     their rules are gone, the rules of the Ingresses with the new CA wait, as for another setting.
//     So a rule never verifies clients against a CA that its Ingress doesn't have.
//   - If loxilb doesn't confirm a PUT, a listener may have kept the previous bundle. Every rule
//     that names the ID is then removed, so that the listener is built again from the stored bundle
//     when the rules are installed again.
//   - The ID is never deleted: a stored bundle that no rule names is harmless.
//
// With a build without the capability, the CA goes in each rule (client_ca_cert_data, see
// mtls.go). The capability is read once: loxilb runs in this container and changes only with the
// image, which restarts the container. A loxilb that restarts in place keeps its rules and its
// certificates, so the rules of one loxilb never mix the two ways.

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"sync"

	loxiapi "github.com/loxilb-io/kube-loxilb/pkg/api"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// clientCACertID is the certificate ID of the client CA of port 443.
	clientCACertID = "loxilb-ingress-443-client-ca"

	clientCANotLoadedReason = "ClientCANotLoaded"
)

// clientCAStore remembers whether loxilb takes the client CA by certificate ID.
type clientCAStore struct {
	mu sync.Mutex
	// byCertID is nil until loxilb has answered.
	byCertID *bool
}

// detectClientCAByCertID asks loxilb, once, whether it takes the client CA by certificate ID.
func (r *LoxilbIngressReconciler) detectClientCAByCertID(ctx context.Context) error {
	r.clientCA.mu.Lock()
	defer r.clientCA.mu.Unlock()
	if r.clientCA.byCertID != nil {
		return nil
	}

	capabilities, err := r.LoxiClient.Capabilities().Get(ctx)
	supported := false
	switch {
	case err == nil:
		supported = capabilities.Ready(loxiapi.CapabilityFrontendClientCACertID)
	case loxiapi.IsNotFound(err):
		// A build from before the capabilities.
	default:
		return fmt.Errorf("failed to read the capabilities of loxilb: %w", err)
	}
	r.clientCA.byCertID = &supported
	log.FromContext(ctx).Info("client CA of HTTPS rules", "byCertificateID", supported)
	return nil
}

// clientCAByCertID reports whether the rules name the client CA by certificate ID. False until
// detectClientCAByCertID has had an answer.
func (r *LoxilbIngressReconciler) clientCAByCertID() bool {
	r.clientCA.mu.Lock()
	defer r.clientCA.mu.Unlock()
	return r.clientCA.byCertID != nil && *r.clientCA.byCertID
}

// frontendByCertID returns the mtls_frontend of a rule that names the client CA by certificate ID
// instead of carrying it.
func frontendByCertID(f *loxiapi.MtlsFrontend) *loxiapi.MtlsFrontend {
	if f == nil {
		return nil
	}
	byID := *f
	byID.ClientCaPath = ""
	byID.ClientCaCertData = ""
	byID.ClientCaCertId = clientCACertID
	return &byID
}

// namesClientCA reports whether a rule verifies clients against the bundle stored under
// clientCACertID.
func namesClientCA(service loxiapi.LoadBalancerService) bool {
	return service.MtlsFrontend != nil && service.MtlsFrontend.ClientCaCertId == clientCACertID
}

// installClientCA makes loxilb's certificate store hold the client CA of the Ingress before the
// rules that name it are installed. The rules are held back while the stored CA can't be replaced
// yet; they are returned as a clientCertInUseError.
func (r *LoxilbIngressReconciler) installClientCA(ctx context.Context, ingress *netv1.Ingress, models, installed []loxiapi.LoadBalancerModel) (ready []loxiapi.LoadBalancerModel, waiting []error, err error) {
	named := false
	for _, model := range models {
		named = named || namesClientCA(model.Service)
	}
	if !named {
		return models, nil, nil
	}

	// The rules come from this setting, so it can be read.
	frontend, err := r.getMtlsFrontendConfig(ctx, ingress)
	if err != nil {
		return nil, nil, err
	}
	decoded, err := base64.StdEncoding.DecodeString(frontend.ClientCaCertData)
	if err != nil {
		return nil, nil, fmt.Errorf("client CA of Ingress %s: %w", client.ObjectKeyFromObject(ingress), err)
	}
	// loxilb compares bundles without the blank space around them, and so does clientCertPolicy.
	bundle := string(bytes.TrimSpace(decoded))
	policy := clientCertPolicyOf(frontend)

	waitFor, err := r.storeClientCA(ctx, ingress, bundle, policy, installed)
	if err != nil {
		return nil, nil, err
	}
	if waitFor == "" {
		return models, nil, nil
	}

	wait := &clientCertInUseError{port: httpsPort, rule: waitFor}
	ready = make([]loxiapi.LoadBalancerModel, 0, len(models))
	for _, model := range models {
		if namesClientCA(model.Service) {
			wait.paths++
		} else {
			ready = append(ready, model)
		}
	}
	return ready, []error{wait}, nil
}

// storeClientCA makes the certificate store hold bundle under clientCACertID. It returns the name
// of a rule to wait for when the stored bundle is another and a rule of an Ingress with another
// setting than policy names it.
func (r *LoxilbIngressReconciler) storeClientCA(ctx context.Context, ingress *netv1.Ingress, bundle string, policy clientCertPolicy, installed []loxiapi.LoadBalancerModel) (string, error) {
	logger := log.FromContext(ctx)
	certs := r.LoxiClient.Cert()
	want := &loxiapi.Cert{CertId: clientCACertID, Usage: loxiapi.CertUsageCA, CertPem: bundle + "\n"}

	stored, err := certs.Get(ctx, clientCACertID)
	if loxiapi.IsNotFound(err) {
		if _, err := certs.Create(ctx, want); err != nil {
			return "", fmt.Errorf("failed to store the client CA of port %d in loxilb: %w", httpsPort, err)
		}
		logger.Info("stored the client CA of port 443", "certId", clientCACertID, "Ingress", client.ObjectKeyFromObject(ingress))
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("failed to read the client CA of port %d from loxilb: %w", httpsPort, err)
	}
	if stored.Usage != "" && stored.Usage != loxiapi.CertUsageCA {
		// The usage of an ID is fixed when it is created.
		return "", fmt.Errorf("loxilb has the certificate ID %s with usage %q, not a client CA", clientCACertID, stored.Usage)
	}
	if strings.TrimSpace(stored.CertPem) == bundle && strings.TrimSpace(stored.ChainPem) == "" {
		return "", nil
	}

	waitFor, err := r.ruleWithOtherClientCA(ctx, policy, installed)
	if err != nil || waitFor != "" {
		return waitFor, err
	}

	if err := certs.Update(ctx, want); err != nil {
		if loxiapi.IsNotFound(err) {
			return "", fmt.Errorf("the client CA of port %d was removed from loxilb meanwhile", httpsPort)
		}
		r.dropClientCARules(ctx, ingress, installed, err)
		return "", fmt.Errorf("loxilb didn't confirm the new client CA of port %d: %w", httpsPort, err)
	}
	logger.Info("replaced the client CA of port 443", "certId", clientCACertID, "Ingress", client.ObjectKeyFromObject(ingress))
	return "", nil
}

// ruleWithOtherClientCA returns a rule that names the stored client CA and belongs to an Ingress
// whose setting isn't policy, or to no Ingress; "" when there is none. Such an Ingress leaves out
// its HTTPS paths, so its rules go when it is reconciled.
func (r *LoxilbIngressReconciler) ruleWithOtherClientCA(ctx context.Context, policy clientCertPolicy, installed []loxiapi.LoadBalancerModel) (string, error) {
	agrees := map[types.NamespacedName]bool{}
	for _, rule := range installed {
		if !namesClientCA(rule.Service) {
			continue
		}
		key, ok := ruleIngress(rule.Service.Name)
		if !ok {
			return rule.Service.Name, nil
		}
		agree, seen := agrees[key]
		if !seen {
			var err error
			if agree, err = r.hasClientCertPolicy(ctx, key, policy); err != nil {
				return "", err
			}
			agrees[key] = agree
		}
		if !agree {
			return rule.Service.Name, nil
		}
	}
	return "", nil
}

// hasClientCertPolicy reports whether the Ingress exists, has HTTPS paths and asks for policy.
func (r *LoxilbIngressReconciler) hasClientCertPolicy(ctx context.Context, key types.NamespacedName, policy clientCertPolicy) (bool, error) {
	ing := &netv1.Ingress{}
	if err := r.Get(ctx, key, ing); err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to get Ingress %s for the client CA of port %d: %w", key, httpsPort, err)
	}
	if !r.hasHTTPSPaths(ing) {
		return false, nil
	}
	frontend, err := r.getMtlsFrontendConfig(ctx, ing)
	if err != nil {
		// The Ingress installs nothing.
		return false, nil
	}
	return len(policy.differences(clientCertPolicyOf(frontend))) == 0, nil
}

// ruleIngress returns the Ingress of a rule named <namespace>_<name> or <namespace>_<name>_https.
// Neither a namespace nor a name can hold "_".
func ruleIngress(rule string) (types.NamespacedName, bool) {
	ns, name, ok := strings.Cut(strings.TrimSuffix(rule, "_https"), "_")
	if !ok || ns == "" || name == "" || strings.Contains(name, "_") {
		return types.NamespacedName{}, false
	}
	return types.NamespacedName{Namespace: ns, Name: name}, true
}

// dropClientCARules removes every rule that names the stored client CA after loxilb didn't confirm
// a PUT of it. The Ingresses whose rules go lose this Pod's programmed mark, which also has them
// reconciled again (see onlyOthersMarksChanged), and install the rules again from the stored CA.
func (r *LoxilbIngressReconciler) dropClientCARules(ctx context.Context, ingress *netv1.Ingress, installed []loxiapi.LoadBalancerModel, putErr error) {
	logger := log.FromContext(ctx)
	names := map[string]bool{}
	for _, rule := range installed {
		if namesClientCA(rule.Service) {
			names[rule.Service.Name] = true
		}
	}

	for name := range names {
		if err := r.LoxiClient.LoadBalancer().DeleteByName(ctx, name); err != nil {
			logger.Error(err, "failed to remove a rule that uses the client CA of port 443", "rule", name)
		}
		key, ok := ruleIngress(name)
		if !ok || key == client.ObjectKeyFromObject(ingress) {
			continue
		}
		owner := &netv1.Ingress{}
		if err := r.Get(ctx, key, owner); err == nil {
			r.clearProgrammedOrLog(ctx, owner)
		}
	}

	logger.Error(putErr, "loxilb didn't confirm the new client CA of port 443; removed the rules that use it",
		"certId", clientCACertID, "rules", len(names))
	if r.Recorder != nil {
		r.Recorder.Eventf(ingress, corev1.EventTypeWarning, clientCANotLoadedReason,
			"loxilb didn't confirm the new client CA of port %d, so the %d rule(s) that use it were removed and are installed again: %v",
			httpsPort, len(names), putErr)
	}
}
