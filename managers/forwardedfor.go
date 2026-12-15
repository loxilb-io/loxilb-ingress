package managers

import (
	"context"
	"errors"

	loxiapi "github.com/loxilb-io/kube-loxilb/pkg/api"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"loxilb.io/loxilb-ingress-manager/pkg"
)

// forwardedForIgnoredReason is the reason of the Warning event of an Ingress whose
// loxilb.io/forwarded-for annotation can't be applied.
const forwardedForIgnoredReason = "ForwardedForIgnored"

// errLoxilbVersionUnknown is returned while loxilb hasn't told its version, and so whether it
// writes the X-Forwarded-* headers of a rule.
var errLoxilbVersionUnknown = errors.New("failed to read the version of loxilb")

// forwardedForAsked reports whether the Ingress asks loxilb to write the X-Forwarded-* headers.
// Only "true" asks, as with loxilb.io/mtls-frontend-require-cn.
func forwardedForAsked(ingress *netv1.Ingress) bool {
	return ingress.Annotations[pkg.ForwardedForAnnotation] == "true"
}

// forwardedFor reports whether the HTTP and HTTPS rules of the Ingress set forwarded_for: when the
// Ingress asks for it and loxilb lists the feature in GET /netlox/v1/version.
//
// A loxilb without the feature takes the field without writing the headers, and leaves it out when
// the rule is read back, so the rules would look changed on every reconcile. The field isn't sent
// to it; the Ingress gets a Warning event instead.
func (r *LoxilbIngressReconciler) forwardedFor(ctx context.Context, ingress *netv1.Ingress) (bool, error) {
	if !forwardedForAsked(ingress) {
		return false, nil
	}
	// The client reads the version when loxilb first answers its health check, but that query may
	// have failed. DetectFlavor asks again until loxilb answers, and keeps the answer after that:
	// a loxilb that is spawned again in the container is the same build.
	r.LoxiClient.DetectFlavor(ctx)
	if !r.LoxiClient.FlavorDetected() {
		return false, errLoxilbVersionUnknown
	}
	if r.LoxiClient.SupportsFeature(loxiapi.FeatureForwardedFor) {
		return true, nil
	}
	r.reportForwardedForIgnored(ctx, ingress, "loxilb doesn't list the feature "+loxiapi.FeatureForwardedFor)
	return false, nil
}

// reportForwardedForIgnored tells the user that the rules of the Ingress are installed without
// forwarded_for although the Ingress asks for it.
func (r *LoxilbIngressReconciler) reportForwardedForIgnored(ctx context.Context, ingress *netv1.Ingress, why string) {
	log.FromContext(ctx).Info("ignoring the forwarded-for annotation", "Ingress", client.ObjectKeyFromObject(ingress), "reason", why)
	if r.Recorder != nil {
		r.Recorder.Eventf(ingress, corev1.EventTypeWarning, forwardedForIgnoredReason, "%s is ignored: %s", pkg.ForwardedForAnnotation, why)
	}
}

// setForwardedFor sets forwarded_for on every rule.
func setForwardedFor(models []loxiapi.LoadBalancerModel, on bool) {
	for i := range models {
		models[i].Service.ForwardedFor = on
	}
}
