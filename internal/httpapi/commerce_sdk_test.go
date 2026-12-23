package httpapi

import (
	"os/exec"
	"testing"
)

func TestCommerceSDKCheckout(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is required to exercise the browser SDK")
	}
	if output, err := exec.Command(node, "--test", "testdata/commerce-sdk.test.cjs").CombinedOutput(); err != nil {
		t.Fatalf("Commerce SDK tests: %v\n%s", err, output)
	}
}
