package controller

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"strconv"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	gatewayparamsv1alpha1 "github.com/varnish/gateway/api/v1alpha1"
	"github.com/varnish/gateway/internal/ghost"
)

// VarnishCachePolicyReconciler reconciles VarnishCachePolicy objects.
type VarnishCachePolicyReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	Config Config
	Logger *slog.Logger
}

// Reconcile validates a VarnishCachePolicy and triggers re-reconciliation of affected HTTPRoutes.
func (r *VarnishCachePolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := r.Logger.With("vcp", req.NamespacedName)
	log.Debug("reconciling VarnishCachePolicy")

	var vcp gatewayparamsv1alpha1.VarnishCachePolicy
	if err := r.Get(ctx, req.NamespacedName, &vcp); err != nil {
		if apierrors.IsNotFound(err) {
			// The VCP was deleted. Its target is no longer knowable from here,
			// so re-evaluate every sibling in the namespace: a policy that was
			// previously Conflicted may now win (the winning policy could have
			// been the one just deleted). Without this, the loser stays
			// Conflicted until the next informer resync (~10h).
			r.reevaluateSiblings(ctx, req.Namespace, "")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("r.Get(%s): %w", req.NamespacedName, err)
	}

	accepted, reason, message, requeueAfter, err := r.computeCondition(ctx, &vcp)
	if err != nil {
		return ctrl.Result{}, err
	}
	r.setAccepted(&vcp, accepted, reason, message)
	if statusErr := r.Status().Update(ctx, &vcp); statusErr != nil {
		log.Error("failed to update VCP status", "error", statusErr)
	}

	// Whenever this VCP changes, re-evaluate its siblings so their
	// conflict/winner status stays correct (e.g. this policy being created,
	// retargeted, or newly winning demotes/promotes the others). Skip the VCP
	// we just handled to avoid redundant work.
	r.reevaluateSiblings(ctx, vcp.Namespace, vcp.Name)

	log.Debug("VarnishCachePolicy reconciliation complete")
	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

// computeCondition determines the Accepted condition for a VCP without mutating
// or persisting it. It returns the accepted flag, condition reason and message,
// a requeue delay (for transient target-not-found situations), and a non-nil
// error only for unexpected API failures that warrant a controller retry.
func (r *VarnishCachePolicyReconciler) computeCondition(ctx context.Context, vcp *gatewayparamsv1alpha1.VarnishCachePolicy) (bool, string, string, time.Duration, error) {
	// Validate the VCP spec
	if err := r.validateSpec(vcp); err != nil {
		return false, "Invalid", err.Error(), 0, nil
	}

	// Check target exists
	targetKind := string(vcp.Spec.TargetRef.Kind)
	targetName := string(vcp.Spec.TargetRef.Name)

	switch targetKind {
	case "HTTPRoute":
		var route gatewayv1.HTTPRoute
		if err := r.Get(ctx, types.NamespacedName{Name: targetName, Namespace: vcp.Namespace}, &route); err != nil {
			if apierrors.IsNotFound(err) {
				return false, "TargetNotFound",
					fmt.Sprintf("HTTPRoute %q not found in namespace %q", targetName, vcp.Namespace),
					10 * time.Second, nil
			}
			return false, "", "", 0, fmt.Errorf("r.Get(HTTPRoute %s): %w", targetName, err)
		}

		// If sectionName is set, validate it matches a named rule
		if vcp.Spec.TargetRef.SectionName != nil {
			sn := string(*vcp.Spec.TargetRef.SectionName)
			found := false
			for _, rule := range route.Spec.Rules {
				if rule.Name != nil && string(*rule.Name) == sn {
					found = true
					break
				}
			}
			if !found {
				return false, "TargetNotFound",
					fmt.Sprintf("No rule named %q in HTTPRoute %q", sn, targetName), 0, nil
			}
		}

	case "Gateway":
		var gw gatewayv1.Gateway
		if err := r.Get(ctx, types.NamespacedName{Name: targetName, Namespace: vcp.Namespace}, &gw); err != nil {
			if apierrors.IsNotFound(err) {
				return false, "TargetNotFound",
					fmt.Sprintf("Gateway %q not found in namespace %q", targetName, vcp.Namespace),
					10 * time.Second, nil
			}
			return false, "", "", 0, fmt.Errorf("r.Get(Gateway %s): %w", targetName, err)
		}

	default:
		return false, "Invalid",
			fmt.Sprintf("Unsupported target kind %q, must be Gateway or HTTPRoute", targetKind), 0, nil
	}

	// Check for conflicts (another VCP targeting the same route)
	if conflict := r.checkConflict(ctx, vcp); conflict != "" {
		return false, "Conflicted", conflict, 0, nil
	}

	return true, "Accepted", "Policy accepted", 0, nil
}

// reevaluateSiblings recomputes and persists the Accepted condition for other
// VCPs in the namespace, updating only those whose condition actually changed.
// It is called on every reconcile (including deletes) so that a policy which was
// Conflicted is promoted as soon as the winning policy is deleted or retargeted,
// rather than waiting for the informer resync. skipName, when non-empty, is the
// VCP that was just handled by the primary reconcile and is left untouched.
func (r *VarnishCachePolicyReconciler) reevaluateSiblings(ctx context.Context, namespace, skipName string) {
	var vcpList gatewayparamsv1alpha1.VarnishCachePolicyList
	if err := r.List(ctx, &vcpList, client.InNamespace(namespace)); err != nil {
		r.Logger.Error("failed to list VCPs for sibling re-evaluation", "namespace", namespace, "error", err)
		return
	}

	for i := range vcpList.Items {
		sibling := &vcpList.Items[i]
		if skipName != "" && sibling.Name == skipName {
			continue
		}

		accepted, reason, message, _, err := r.computeCondition(ctx, sibling)
		if err != nil {
			// Transient API error while evaluating a sibling; skip it. It will
			// be reconciled on its own or on the next relevant event.
			continue
		}
		if vcpConditionMatches(sibling, accepted, reason, message) {
			continue
		}

		r.setAccepted(sibling, accepted, reason, message)
		if statusErr := r.Status().Update(ctx, sibling); statusErr != nil {
			r.Logger.Error("failed to update sibling VCP status", "vcp", sibling.Name, "error", statusErr)
		}
	}
}

// vcpConditionMatches reports whether the VCP's current Accepted condition
// already equals the given desired values, so an update can be skipped. Avoiding
// no-op writes keeps reevaluateSiblings from churning status (and, with the
// GenerationChangedPredicate, from re-triggering reconciles in a loop).
func vcpConditionMatches(vcp *gatewayparamsv1alpha1.VarnishCachePolicy, accepted bool, reason, message string) bool {
	want := metav1.ConditionFalse
	if accepted {
		want = metav1.ConditionTrue
	}
	for _, ancestor := range vcp.Status.Ancestors {
		for _, cond := range ancestor.Conditions {
			if cond.Type == "Accepted" {
				return cond.Status == want &&
					cond.Reason == reason &&
					cond.Message == message &&
					cond.ObservedGeneration == vcp.Generation
			}
		}
	}
	return false
}

// validateSpec checks the VCP spec for correctness.
func (r *VarnishCachePolicyReconciler) validateSpec(vcp *gatewayparamsv1alpha1.VarnishCachePolicy) error {
	spec := &vcp.Spec

	// Exactly one of defaultTTL or forcedTTL must be set
	hasDefault := spec.DefaultTTL != nil
	hasForced := spec.ForcedTTL != nil
	if hasDefault && hasForced {
		return fmt.Errorf("defaultTTL and forcedTTL are mutually exclusive")
	}
	if !hasDefault && !hasForced {
		return fmt.Errorf("exactly one of defaultTTL or forcedTTL must be set")
	}

	// Validate durations are positive
	if hasDefault && spec.DefaultTTL.Duration <= 0 {
		return fmt.Errorf("defaultTTL must be positive")
	}
	if hasForced && spec.ForcedTTL.Duration <= 0 {
		return fmt.Errorf("forcedTTL must be positive")
	}
	if spec.Grace != nil && spec.Grace.Duration < 0 {
		return fmt.Errorf("grace must be non-negative")
	}
	if spec.Keep != nil && spec.Keep.Duration < 0 {
		return fmt.Errorf("keep must be non-negative")
	}

	// Cache key query params: include and exclude are mutually exclusive
	if spec.CacheKey != nil && spec.CacheKey.QueryParameters != nil {
		qp := spec.CacheKey.QueryParameters
		if len(qp.Include) > 0 && len(qp.Exclude) > 0 {
			return fmt.Errorf("cacheKey.queryParameters.include and exclude are mutually exclusive")
		}
	}

	for i := range spec.CacheRuleOverrides {
		if err := validateCacheRuleOverride(&spec.CacheRuleOverrides[i]); err != nil {
			return fmt.Errorf("cacheRuleOverrides[%d]: %w", i, err)
		}
	}

	// Target group must be gateway.networking.k8s.io
	if string(spec.TargetRef.Group) != "gateway.networking.k8s.io" {
		return fmt.Errorf("targetRef.group must be gateway.networking.k8s.io")
	}

	return nil
}

// validateCacheRuleOverride checks one cacheRuleOverrides entry.
func validateCacheRuleOverride(o *gatewayparamsv1alpha1.CacheRuleOverride) error {
	if len(o.Match.Status) == 0 && len(o.Match.ResponseHeaders) == 0 {
		return fmt.Errorf("match needs at least one of status and responseHeaders")
	}
	for _, s := range o.Match.Status {
		if _, err := parseStatusRange(s); err != nil {
			return err
		}
	}
	for _, h := range o.Match.ResponseHeaders {
		if h.Type != nil && *h.Type == gatewayv1.HeaderMatchRegularExpression {
			if _, err := regexp.Compile(h.Value); err != nil {
				return fmt.Errorf("match.responseHeaders %s: %w", h.Name, err)
			}
		}
	}

	hasSettings := o.DefaultTTL != nil || o.ForcedTTL != nil || o.Grace != nil || o.Keep != nil
	if o.Uncacheable && hasSettings {
		return fmt.Errorf("uncacheable is mutually exclusive with defaultTTL, forcedTTL, grace and keep")
	}
	if !o.Uncacheable && !hasSettings {
		return fmt.Errorf("must set uncacheable or at least one of defaultTTL, forcedTTL, grace and keep")
	}
	if o.DefaultTTL != nil && o.ForcedTTL != nil {
		return fmt.Errorf("defaultTTL and forcedTTL are mutually exclusive")
	}
	// Ghost works in whole seconds.
	if o.DefaultTTL != nil && o.DefaultTTL.Duration < time.Second {
		return fmt.Errorf("defaultTTL must be at least 1s")
	}
	if o.ForcedTTL != nil && o.ForcedTTL.Duration < time.Second {
		return fmt.Errorf("forcedTTL must be at least 1s")
	}
	if o.Grace != nil && o.Grace.Duration < 0 {
		return fmt.Errorf("grace must be non-negative")
	}
	if o.Keep != nil && o.Keep.Duration < 0 {
		return fmt.Errorf("keep must be non-negative")
	}
	return nil
}

var statusRangeRe = regexp.MustCompile(`^(?:([1-5])xx|([1-5][0-9]{2})(?:-([1-5][0-9]{2}))?)$`)

// parseStatusRange parses a status condition: "404", "4xx" or "500-504".
func parseStatusRange(s string) (ghost.StatusRange, error) {
	m := statusRangeRe.FindStringSubmatch(s)
	if m == nil {
		return ghost.StatusRange{}, fmt.Errorf("match.status %q: want a code (404), a class (4xx) or a range (500-504)", s)
	}
	if m[1] != "" {
		class, _ := strconv.Atoi(m[1])
		return ghost.StatusRange{Min: class * 100, Max: class*100 + 99}, nil
	}
	lo, _ := strconv.Atoi(m[2])
	hi := lo
	if m[3] != "" {
		hi, _ = strconv.Atoi(m[3])
	}
	if lo > hi {
		return ghost.StatusRange{}, fmt.Errorf("match.status %q: range is reversed", s)
	}
	return ghost.StatusRange{Min: lo, Max: hi}, nil
}

// checkConflict checks if another VCP targets the same resource with the same scope.
// Returns empty string if no conflict, or a conflict message.
func (r *VarnishCachePolicyReconciler) checkConflict(ctx context.Context, vcp *gatewayparamsv1alpha1.VarnishCachePolicy) string {
	var vcpList gatewayparamsv1alpha1.VarnishCachePolicyList
	if err := r.List(ctx, &vcpList, client.InNamespace(vcp.Namespace)); err != nil {
		return ""
	}

	for _, other := range vcpList.Items {
		if other.Name == vcp.Name {
			continue
		}
		// Same target kind, group, and name?
		if string(other.Spec.TargetRef.Kind) != string(vcp.Spec.TargetRef.Kind) {
			continue
		}
		if string(other.Spec.TargetRef.Name) != string(vcp.Spec.TargetRef.Name) {
			continue
		}
		// Same sectionName (or both nil)?
		otherSN := ""
		if other.Spec.TargetRef.SectionName != nil {
			otherSN = string(*other.Spec.TargetRef.SectionName)
		}
		thisSN := ""
		if vcp.Spec.TargetRef.SectionName != nil {
			thisSN = string(*vcp.Spec.TargetRef.SectionName)
		}
		if otherSN != thisSN {
			continue
		}

		// Conflict! Oldest wins (by creation timestamp, then name).
		if other.CreationTimestamp.Before(&vcp.CreationTimestamp) ||
			(other.CreationTimestamp.Equal(&vcp.CreationTimestamp) && other.Name < vcp.Name) {
			return fmt.Sprintf("Conflicts with VarnishCachePolicy %q (older policy takes precedence)", other.Name)
		}
	}

	return ""
}

// setAccepted sets the Accepted condition on the VCP status.
func (r *VarnishCachePolicyReconciler) setAccepted(vcp *gatewayparamsv1alpha1.VarnishCachePolicy, accepted bool, reason, message string) {
	statusVal := metav1.ConditionFalse
	if accepted {
		statusVal = metav1.ConditionTrue
	}

	condition := metav1.Condition{
		Type:               "Accepted",
		Status:             statusVal,
		ObservedGeneration: vcp.Generation,
		LastTransitionTime: metav1.Now(),
		Reason:             reason,
		Message:            message,
	}

	// For now, use a simple status with conditions rather than full PolicyAncestorStatus.
	// We store conditions in ancestors[0] with a self-referencing ancestorRef.
	if len(vcp.Status.Ancestors) == 0 {
		vcp.Status.Ancestors = make([]gatewayparamsv1alpha1.VarnishCachePolicyAncestorStatus, 1)
	}
	vcp.Status.Ancestors[0] = gatewayparamsv1alpha1.VarnishCachePolicyAncestorStatus{
		AncestorRef:    vcp.Spec.TargetRef,
		ControllerName: ControllerName,
		Conditions:     []metav1.Condition{condition},
	}
}

// findVCPsForHTTPRoute returns reconcile requests for all VCPs targeting this HTTPRoute.
func (r *VarnishCachePolicyReconciler) findVCPsForHTTPRoute(ctx context.Context, obj client.Object) []reconcile.Request {
	route, ok := obj.(*gatewayv1.HTTPRoute)
	if !ok {
		return nil
	}

	var vcpList gatewayparamsv1alpha1.VarnishCachePolicyList
	if err := r.List(ctx, &vcpList, client.InNamespace(route.Namespace)); err != nil {
		return nil
	}

	var requests []reconcile.Request
	for _, vcp := range vcpList.Items {
		if string(vcp.Spec.TargetRef.Kind) == "HTTPRoute" && string(vcp.Spec.TargetRef.Name) == route.Name {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      vcp.Name,
					Namespace: vcp.Namespace,
				},
			})
		}
	}
	return requests
}

// findVCPsForGateway returns reconcile requests for all VCPs targeting this Gateway.
func (r *VarnishCachePolicyReconciler) findVCPsForGateway(ctx context.Context, obj client.Object) []reconcile.Request {
	gw, ok := obj.(*gatewayv1.Gateway)
	if !ok {
		return nil
	}

	var vcpList gatewayparamsv1alpha1.VarnishCachePolicyList
	if err := r.List(ctx, &vcpList, client.InNamespace(gw.Namespace)); err != nil {
		return nil
	}

	var requests []reconcile.Request
	for _, vcp := range vcpList.Items {
		if string(vcp.Spec.TargetRef.Kind) == "Gateway" && string(vcp.Spec.TargetRef.Name) == gw.Name {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      vcp.Name,
					Namespace: vcp.Namespace,
				},
			})
		}
	}
	return requests
}

// SetupWithManager sets up the VCP controller with the Manager.
func (r *VarnishCachePolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{RateLimiter: defaultRateLimiter()}).
		// GenerationChangedPredicate ignores status-only updates. This matters
		// because reevaluateSiblings writes sibling status; without it, those
		// writes (and our own status writes) would re-trigger reconciles in a
		// loop. Spec changes (generation bump), creates, and deletes still fire.
		For(&gatewayparamsv1alpha1.VarnishCachePolicy{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(
			&gatewayv1.HTTPRoute{},
			handler.EnqueueRequestsFromMapFunc(r.findVCPsForHTTPRoute),
		).
		Watches(
			&gatewayv1.Gateway{},
			handler.EnqueueRequestsFromMapFunc(r.findVCPsForGateway),
		).
		Complete(r)
}

// ResolveCachePolicyForRoute looks up VCPs and returns the CachePolicy for a route
// and the "namespace/name" of the VCP it comes from.
// Precedence: rule-level VCP > route-level VCP > gateway-level VCP.
// Returns a nil policy if no VCP applies (route stays in pass mode).
func ResolveCachePolicyForRoute(ctx context.Context, c client.Client, route *gatewayv1.HTTPRoute, gateway *gatewayv1.Gateway, ruleName string) (string, *ghost.CachePolicy) {
	var vcpList gatewayparamsv1alpha1.VarnishCachePolicyList
	if err := c.List(ctx, &vcpList, client.InNamespace(route.Namespace)); err != nil {
		return "", nil
	}

	// Also check gateway namespace for gateway-level VCPs
	var gwVCPs gatewayparamsv1alpha1.VarnishCachePolicyList
	if gateway != nil && gateway.Namespace != route.Namespace {
		if err := c.List(ctx, &gwVCPs, client.InNamespace(gateway.Namespace)); err == nil {
			vcpList.Items = append(vcpList.Items, gwVCPs.Items...)
		}
	}

	// Find applicable VCPs by precedence level
	var ruleVCP, routeVCP, gatewayVCP *gatewayparamsv1alpha1.VarnishCachePolicy

	for i := range vcpList.Items {
		vcp := &vcpList.Items[i]

		// Skip VCPs that are not accepted (check status)
		if !isVCPAccepted(vcp) {
			continue
		}

		targetKind := string(vcp.Spec.TargetRef.Kind)
		targetName := string(vcp.Spec.TargetRef.Name)

		// PolicyTargetReference has no namespace field: a VCP always targets a
		// resource in its own namespace (Reconcile validates the target there).
		// We list VCPs from both the route's and the gateway's namespaces, so we
		// must match each VCP against the resource that lives in *its* namespace.
		// Otherwise a same-named Gateway/HTTPRoute in another namespace (with
		// cross-namespace route attachment) could silently pull in a foreign
		// policy.
		routeMatch := targetKind == "HTTPRoute" && targetName == route.Name && vcp.Namespace == route.Namespace
		gatewayMatch := targetKind == "Gateway" && gateway != nil && targetName == gateway.Name && vcp.Namespace == gateway.Namespace

		switch {
		case routeMatch && vcp.Spec.TargetRef.SectionName != nil:
			// Rule-level VCP
			sn := string(*vcp.Spec.TargetRef.SectionName)
			if ruleName != "" && sn == ruleName {
				if ruleVCP == nil || isOlder(vcp, ruleVCP) {
					ruleVCP = vcp
				}
			}

		case routeMatch && vcp.Spec.TargetRef.SectionName == nil:
			// Route-level VCP
			if routeVCP == nil || isOlder(vcp, routeVCP) {
				routeVCP = vcp
			}

		case gatewayMatch:
			// Gateway-level VCP
			if gatewayVCP == nil || isOlder(vcp, gatewayVCP) {
				gatewayVCP = vcp
			}
		}
	}

	// Most specific wins
	var winner *gatewayparamsv1alpha1.VarnishCachePolicy
	switch {
	case ruleVCP != nil:
		winner = ruleVCP
	case routeVCP != nil:
		winner = routeVCP
	case gatewayVCP != nil:
		winner = gatewayVCP
	default:
		return "", nil
	}

	return winner.Namespace + "/" + winner.Name, specToCachePolicy(&winner.Spec)
}

// isVCPAccepted checks if a VCP has been accepted (status condition) for its
// current spec. A condition whose ObservedGeneration lags vcp.Generation is
// stale (the spec was edited and not yet revalidated) and is not trusted.
func isVCPAccepted(vcp *gatewayparamsv1alpha1.VarnishCachePolicy) bool {
	for _, ancestor := range vcp.Status.Ancestors {
		for _, cond := range ancestor.Conditions {
			if cond.Type == "Accepted" && cond.Status == metav1.ConditionTrue &&
				cond.ObservedGeneration == vcp.Generation {
				return true
			}
		}
	}
	// No accepted condition found — treat as not accepted (safe default)
	return false
}

// isOlder returns true if a is older than b (for conflict resolution).
func isOlder(a, b *gatewayparamsv1alpha1.VarnishCachePolicy) bool {
	if a.CreationTimestamp.Before(&b.CreationTimestamp) {
		return true
	}
	if a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return a.Name < b.Name
	}
	return false
}

// specToCachePolicy converts a VCP spec to a ghost.CachePolicy for routing.json.
func specToCachePolicy(spec *gatewayparamsv1alpha1.VarnishCachePolicySpec) *ghost.CachePolicy {
	cp := &ghost.CachePolicy{
		DefaultTTLSeconds: wholeSeconds(spec.DefaultTTL),
		ForcedTTLSeconds:  wholeSeconds(spec.ForcedTTL),
		GraceSeconds:      wholeSeconds(spec.Grace),
		KeepSeconds:       wholeSeconds(spec.Keep),
	}

	if spec.CacheKey != nil {
		ck := &ghost.CacheKeyConfig{}
		hasData := false

		if len(spec.CacheKey.Headers) > 0 {
			ck.Headers = spec.CacheKey.Headers
			hasData = true
		}
		if spec.CacheKey.QueryParameters != nil {
			if len(spec.CacheKey.QueryParameters.Include) > 0 {
				ck.QueryParamsInclude = spec.CacheKey.QueryParameters.Include
				hasData = true
			}
			if len(spec.CacheKey.QueryParameters.Exclude) > 0 {
				ck.QueryParamsExclude = spec.CacheKey.QueryParameters.Exclude
				hasData = true
			}
		}

		if hasData {
			cp.CacheKey = ck
		}
	}

	if spec.Bypass != nil && len(spec.Bypass.Headers) > 0 {
		for _, h := range spec.Bypass.Headers {
			cp.BypassHeaders = append(cp.BypassHeaders, ghost.BypassHeaderConfig{
				Name:       h.Name,
				ValueRegex: h.ValueRegex,
			})
		}
	}

	for i := range spec.CacheRuleOverrides {
		cp.Overrides = append(cp.Overrides, toCacheOverride(&spec.CacheRuleOverrides[i]))
	}

	return cp
}

// toCacheOverride converts a validated cacheRuleOverrides entry.
func toCacheOverride(o *gatewayparamsv1alpha1.CacheRuleOverride) ghost.CacheOverride {
	out := ghost.CacheOverride{
		DefaultTTLSeconds: wholeSeconds(o.DefaultTTL),
		ForcedTTLSeconds:  wholeSeconds(o.ForcedTTL),
		GraceSeconds:      wholeSeconds(o.Grace),
		KeepSeconds:       wholeSeconds(o.Keep),
		Uncacheable:       o.Uncacheable,
	}
	for _, s := range o.Match.Status {
		if sr, err := parseStatusRange(s); err == nil {
			out.Status = append(out.Status, sr)
		}
	}
	for _, h := range o.Match.ResponseHeaders {
		matchType := ghost.MatchTypeExact
		if h.Type != nil && *h.Type == gatewayv1.HeaderMatchRegularExpression {
			matchType = ghost.MatchTypeRegularExpression
		}
		out.ResponseHeaders = append(out.ResponseHeaders, ghost.HeaderMatch{
			Name:  string(h.Name),
			Value: h.Value,
			Type:  matchType,
		})
	}
	return out
}

// wholeSeconds rounds an optional duration to seconds; nil stays nil.
func wholeSeconds(d *metav1.Duration) *int {
	if d == nil {
		return nil
	}
	seconds := int(math.Round(d.Duration.Seconds()))
	return &seconds
}
