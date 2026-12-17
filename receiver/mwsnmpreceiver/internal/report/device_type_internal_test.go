package report

import "testing"

// Same mapping as Datadog's getDeviceType: lowercased, and "other" when empty or unsupported.
func TestDeviceType(t *testing.T) {
	for profileType, want := range map[string]string{
		"switch": "switch", "PDU": "pdu", "SD-WAN": "sd-wan", " WLC ": "wlc",
		"": "other", "toaster": "other",
	} {
		if got := deviceType(profileType); got != want {
			t.Errorf("deviceType(%q) = %q, want %q", profileType, got, want)
		}
	}
}
