package sub

import "testing"

func TestIsDodoClient(t *testing.T) {
	for _, tc := range []struct {
		userAgent string
		want      bool
	}{
		{"DoDoApp/2.5.5", true},
		{"dodoapp/2.5.5", true},
		{"DoDoApp/2.5.5 (Android; Pixel 8)", true},
		{"DoDoApp", false},
		{"DoDoApp-GeoData", false},
		{"Mozilla/5.0 DoDoApp/2.5.5", false},
		{"Happ/1.2.0 (iPhone; iOS 17.5)", false},
		{"v2rayNG/1.8.5", false},
		{"", false},
	} {
		if got := IsDodoClient(tc.userAgent); got != tc.want {
			t.Errorf("IsDodoClient(%q) = %v, want %v", tc.userAgent, got, tc.want)
		}
	}
}
