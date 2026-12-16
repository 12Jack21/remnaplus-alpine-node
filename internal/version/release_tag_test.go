package version

import "testing"

func TestReleaseTag(t *testing.T) {
	previous := Version
	t.Cleanup(func() { Version = previous })

	for _, tc := range []struct {
		version string
		want    string
	}{
		{"1.0.16", "v1.0.16"},
		{"v1.0.16", "v1.0.16"},
		{" 1.0.16 ", "v1.0.16"},
	} {
		Version = tc.version
		got := ReleaseTag()
		if got == nil || *got != tc.want {
			t.Fatalf("ReleaseTag() for %q = %v, want %q", tc.version, got, tc.want)
		}
	}

	Version = " "
	if got := ReleaseTag(); got != nil {
		t.Fatalf("ReleaseTag() for empty Version = %q, want nil", *got)
	}
}
