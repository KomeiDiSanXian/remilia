package backup

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func TestCheckToolCompatibilitySemverMatrix766(t *testing.T) {
	cases := []struct {
		name    string
		archive string
		current string
		reject  bool
	}{
		{"empty-archive", "", "v2.0.0", false},
		{"empty-current", "v2.0.0", "", false},
		{"dev-archive", "dev", "v2.0.0", false},
		{"dev-current", "v2.0.0", "dev", false},
		{"invalid-archive", "not-a-version", "v2.0.0", false},
		{"invalid-current", "v2.0.0", "unknown", false},
		{"equal", "v2.0.0", "v2.0.0", false},
		{"older-patch", "v2.0.0", "v2.0.1", false},
		{"older-minor", "v2.0.9", "v2.1.0", false},
		{"older-major", "v1.9.9", "v2.0.0", false},
		{"newer-patch", "v2.0.1", "v2.0.0", true},
		{"newer-minor", "v2.1.0", "v2.0.9", true},
		{"newer-major", "v3.0.0", "v2.9.9", true},
		{"no-v-prefix", "2.1.0", "2.0.0", true},
		{"build-metadata", "v2.0.0+build.5", "v2.0.0", false},
		{"prerelease-older-than-release", "v2.0.0-rc.1", "v2.0.0", false},
		{"release-newer-than-prerelease", "v2.0.0", "v2.0.0-rc.1", true},
		{"prerelease-order", "v2.0.0-rc.2", "v2.0.0-rc.1", true},
		{"prerelease-numeric-vs-alpha", "v2.0.0-1", "v2.0.0-alpha", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manifest := Manifest{Tool: ToolInfo{FrameworkVersion: tc.archive}}
			err := CheckToolCompatibility(manifest, tc.current)
			if tc.reject {
				if !errors.Is(err, ErrIncompatibleFramework) {
					t.Fatalf("CheckToolCompatibility(%q, %q) = %v, want ErrIncompatibleFramework", tc.archive, tc.current, err)
				}
				if err == nil || !containsAll(err.Error(), tc.archive, tc.current, "upgrade remilia") {
					t.Fatalf("error = %v, want archive/current versions and upgrade hint", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("CheckToolCompatibility(%q, %q) = %v, want nil", tc.archive, tc.current, err)
			}
		})
	}
}

func containsAll(s string, wants ...string) bool {
	for _, want := range wants {
		found := false
		for i := 0; i+len(want) <= len(s); i++ {
			if s[i:i+len(want)] == want {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func makeArchiveWithFramework766(t *testing.T, frameworkVersion string) []byte {
	t.Helper()
	ctx := context.Background()
	data := []byte("hello")
	var payload bytes.Buffer
	if err := EncodeStateRecords(ctx, &payload, AccountScope(testAccount), nil, []StateRecord{
		{Namespace: testAccount + "/misc", Key: "k", Value: data},
	}); err != nil {
		t.Fatalf("EncodeStateRecords: %v", err)
	}
	comp := validComponent(testAccount+"/misc", "misc", KindState, testAccount, StatePayloadFormat, 1, payload.Bytes())
	man := testManifest([]string{testAccount}, comp)
	man.Tool.FrameworkVersion = frameworkVersion
	var buf bytes.Buffer
	if err := WriteArchive(&buf, man, []ArchiveEntry{{Component: comp, Data: payload.Bytes()}}); err != nil {
		t.Fatalf("WriteArchive: %v", err)
	}
	return buf.Bytes()
}

// 回归 #766：VerifyReader/DecodeReader 在 CurrentFrameworkVersion 较旧时
// fail closed，较新/相等/未提供时放行。
func TestBackupVerifyAndDecodeFrameworkCompatibility766(t *testing.T) {
	raw := makeArchiveWithFramework766(t, "v2.1.0")

	report, err := VerifyReader(bytes.NewReader(raw), VerifyOptions{CurrentFrameworkVersion: "v2.0.0"})
	if !errors.Is(err, ErrIncompatibleFramework) {
		t.Fatalf("VerifyReader future framework = %v, want ErrIncompatibleFramework", err)
	}
	if report.Manifest.Format != "" {
		t.Fatalf("rejected verify returned partial report: %+v", report)
	}
	archive, err := DecodeReader(bytes.NewReader(raw), VerifyOptions{CurrentFrameworkVersion: "v2.0.0"})
	if !errors.Is(err, ErrIncompatibleFramework) || archive != nil {
		t.Fatalf("DecodeReader future framework = archive %v err %v, want nil + ErrIncompatibleFramework", archive, err)
	}

	for _, current := range []string{"v2.1.0", "v2.2.0", "v3.0.0"} {
		if _, err := VerifyReader(bytes.NewReader(raw), VerifyOptions{CurrentFrameworkVersion: current}); err != nil {
			t.Fatalf("VerifyReader current %s = %v, want nil", current, err)
		}
		decoded, err := DecodeReader(bytes.NewReader(raw), VerifyOptions{CurrentFrameworkVersion: current})
		if err != nil || decoded == nil || len(decoded.Components) != 1 {
			t.Fatalf("DecodeReader current %s = %+v/%v, want 1 component", current, decoded, err)
		}
	}
	// 未提供当前版本（库调用方兼容）保持不检查。
	if _, err := VerifyReader(bytes.NewReader(raw), VerifyOptions{}); err != nil {
		t.Fatalf("VerifyReader without current version = %v, want nil", err)
	}
	// 旧 framework 归档可被新版本读取。
	oldRaw := makeArchiveWithFramework766(t, "v2.0.0")
	if _, err := VerifyReader(bytes.NewReader(oldRaw), VerifyOptions{CurrentFrameworkVersion: "v2.1.0"}); err != nil {
		t.Fatalf("VerifyReader old archive on newer current = %v, want nil", err)
	}
}
