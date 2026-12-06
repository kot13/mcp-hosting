package capabilities

// DynamicPagesStatus controls the build-wide release hold. Installations must
// additionally verify the renderer before advertising or accepting dynamic pages.
var DynamicPagesStatus = StatusAvailable

const DynamicPagesUnavailableReason = "dynamic pages require an available isolated renderer"

func DynamicPagesAvailable() bool { return DynamicPagesStatus == StatusAvailable }

func DynamicPagesHoldReason() string {
	if DynamicPagesAvailable() {
		return ""
	}
	return DynamicPagesUnavailableReason
}

// WithDynamicRenderer reports the capability available to this installation.
func (catalog Catalog) WithDynamicRenderer(ready bool) Catalog {
	if !ready {
		for i := range catalog.Capabilities {
			if catalog.Capabilities[i].ID == "core.dynamic_pages" {
				catalog.Capabilities[i].Status = StatusUnavailable
				catalog.Capabilities[i].Reason = DynamicPagesUnavailableReason
			}
		}
	}
	return catalog
}
