//go:build !server

package desktop

import "testing"

func TestLowPortsOnly(t *testing.T) {
	for _, tt := range []struct {
		goos      string
		allowHigh bool
		want      bool
	}{{"linux", false, true}, {"linux", true, false}, {"darwin", false, false}, {"windows", false, false}} {
		if got := lowPortsOnly(tt.goos, tt.allowHigh); got != tt.want {
			t.Errorf("lowPortsOnly(%q, %v) = %v", tt.goos, tt.allowHigh, got)
		}
	}
}
