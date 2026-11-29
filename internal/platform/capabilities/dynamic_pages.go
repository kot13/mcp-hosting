package capabilities

// DynamicPagesStatus is the single runtime switch for declarative dynamic
// pages (backend/routes.json). The capability catalog, the deployment path and
// the development contract all read it, so an agent can never be told the
// feature is available while a bundle with routes is rejected — or published
// without a guard.
//
// Stage 010 ships available from 0.2.0: the security review findings are
// closed, including ADR-0033 §3 — a render that computes without emitting
// output is killed by a supervised child process (renderworker, enabled with
// RENDER_WORKER_PATH). The switch is kept, not deleted: it is how a future
// defect can hold the feature without a code change, and every path that can
// activate or serve a dynamic release honours it.
var DynamicPagesStatus = StatusAvailable

// DynamicPagesAvailable reports whether this build serves dynamic pages.
func DynamicPagesAvailable() bool { return DynamicPagesStatus == StatusAvailable }

// DynamicPagesHoldReason explains why dynamic pages are not available while
// the switch is closed. It is empty when the feature is available.
func DynamicPagesHoldReason() string {
	if DynamicPagesAvailable() {
		return ""
	}
	return "hold: creating a bundle with backend.routes is not supported by this build; " +
		"declarative dynamic pages have been held out of this release (ADR-0033)"
}
