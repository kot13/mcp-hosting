package capabilities

// DynamicPagesStatus is the single runtime switch for declarative dynamic
// pages (backend/routes.json). The capability catalog, the deployment path and
// the development contract all read it, so an agent can never be told the
// feature is available while a bundle with routes is rejected — or published
// without a guard.
//
// Stage 010 is on hold: the security review found that a runaway render cannot
// yet be interrupted (a worker pool is the chosen design, ADR-0033 §3) and the
// review of the remaining findings is still open. A bundle that declares
// backend.routes is rejected at validation, before any template is compiled.
var DynamicPagesStatus = StatusPlanned

// DynamicPagesAvailable reports whether this build serves dynamic pages.
func DynamicPagesAvailable() bool { return DynamicPagesStatus == StatusAvailable }

// DynamicPagesHoldReason explains why dynamic pages are not available while
// the switch is closed. It is empty when the feature is available.
func DynamicPagesHoldReason() string {
	if DynamicPagesAvailable() {
		return ""
	}
	return "hold: creating a bundle with backend.routes is not supported by this build; " +
		"declarative dynamic pages are held out of the release until the security review " +
		"closes (ADR-0033 §3)"
}
