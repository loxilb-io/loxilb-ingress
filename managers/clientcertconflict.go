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

// Client certificate conflict report
//
// A Pod that leaves out the HTTPS paths of an Ingress because the Ingress asks for another client
// certificate setting than port 443 follows (see clientcertpolicy.go) records that on the Ingress,
// next to its programmed mark (see programmed.go):
//
//	metadata.annotations["loxilb.io/client-cert-conflict.<Pod name>"] =
//		{"generation":3,"owner":"<namespace>/<name>","differ":["mode"],"paths":1}
//
//   - generation is the metadata.generation of the Ingress the Pod decided on. The client
//     certificate annotations aren't part of the spec, so changing them doesn't change it.
//   - owner is the Ingress whose setting port 443 follows, differ what this Ingress asks for
//     otherwise, with the names of the ClientCertConflict event ("mode", "client CA", "CN check"),
//     and paths the number of HTTPS paths left out.
//
// The Pod writes its key in each reconcile that leaves the paths out for this reason, unless the
// value is already there, and removes it once it doesn't: when it installs them, when the Ingress
// has no HTTPS paths left, when the Ingress leaves the loxilb class, and when the Pod removes the
// rules of the Ingress because they can't be built, as when its mTLS annotations can't be used. A
// reconcile that fails otherwise leaves the key as it is.
//
// The Pod removes what goes away before it writes what comes, so the Ingress never has its mark
// and its key at once. It remembers the Ingresses it wrote its key on, so it removes a key that the
// cache doesn't show yet too. Like the mark, each Pod writes only its own key, and removes its keys
// when it starts. If someone else changes or removes the key, the Pod reconciles the Ingress and
// writes it again (see onlyOthersMarksChanged).

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	netv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const clientCertConflictAnnotationPrefix = "loxilb.io/client-cert-conflict."

// ClientCertConflictAnnotationKey returns the annotation key a loxilb-ingress Pod uses to report
// that it leaves out the HTTPS paths of an Ingress for the client certificate setting of port 443.
func ClientCertConflictAnnotationKey(podName string) (string, error) {
	key := clientCertConflictAnnotationPrefix + podName
	if errs := validation.IsQualifiedName(key); len(errs) > 0 {
		return "", fmt.Errorf("pod name %q does not fit in annotation key %q: %s", podName, key, strings.Join(errs, "; "))
	}
	return key, nil
}

func isClientCertConflictAnnotation(key string) bool {
	return strings.HasPrefix(key, clientCertConflictAnnotationPrefix)
}

// clientCertConflictReport is the value of the annotation. The field order is that of the JSON.
type clientCertConflictReport struct {
	Generation int64    `json:"generation"`
	Owner      string   `json:"owner"`
	Differ     []string `json:"differ"`
	Paths      int      `json:"paths"`
}

// reportedConflicts holds the Ingresses this Pod has written its conflict report on, as far as it
// knows: the cache can lag behind the Pod's own writes.
type reportedConflicts struct {
	mu        sync.Mutex
	ingresses map[types.NamespacedName]struct{}
}

func (s *reportedConflicts) set(key types.NamespacedName, reported bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !reported {
		delete(s.ingresses, key)
		return
	}
	if s.ingresses == nil {
		s.ingresses = map[types.NamespacedName]struct{}{}
	}
	s.ingresses[key] = struct{}{}
}

func (s *reportedConflicts) has(key types.NamespacedName) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.ingresses[key]
	return ok
}

// reportClientCertConflictAnnotation writes this Pod's conflict report on the Ingress, or removes
// it when conflict is nil. A failure is logged and returned, so that the Ingress is tried again.
func (r *LoxilbIngressReconciler) reportClientCertConflictAnnotation(ctx context.Context, ingress *netv1.Ingress, conflict *clientCertConflictError) error {
	if r.ConflictKey == "" {
		return nil
	}
	err := r.patchClientCertConflictAnnotation(ctx, ingress, conflict)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed to report the client certificate conflict", "Ingress", client.ObjectKeyFromObject(ingress), "key", r.ConflictKey)
	}
	return err
}

func (r *LoxilbIngressReconciler) patchClientCertConflictAnnotation(ctx context.Context, ingress *netv1.Ingress, conflict *clientCertConflictError) error {
	key := client.ObjectKeyFromObject(ingress)
	current, reported := ingress.Annotations[r.ConflictKey]
	if conflict == nil {
		if !reported && !r.conflictReports.has(key) {
			return nil
		}
		if err := patchAnnotations(ctx, r.Client, ingress, map[string]*string{r.ConflictKey: nil}); err != nil {
			return err
		}
		r.conflictReports.set(key, false)
		return nil
	}

	report, err := json.Marshal(clientCertConflictReport{
		Generation: ingress.Generation,
		Owner:      conflict.owner.String(),
		Differ:     conflict.differ,
		Paths:      conflict.paths,
	})
	if err != nil {
		return err
	}
	value := string(report)
	if !reported || current != value {
		// Remembered before the patch: a patch that fails may still have been applied.
		r.conflictReports.set(key, true)
		return patchAnnotations(ctx, r.Client, ingress, map[string]*string{r.ConflictKey: &value})
	}
	r.conflictReports.set(key, true)
	return nil
}
