package backup

import (
	"fmt"
	"strconv"
	"strings"
)

// frameworkSemver 是用于归档兼容性比较的最小 semver 表示（#766）。
type frameworkSemver struct {
	major, minor, patch int
	pre                 []string
}

func parseFrameworkSemver(raw string) (frameworkSemver, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return frameworkSemver{}, false
	}
	s = strings.TrimPrefix(s, "v")
	if i := strings.IndexByte(s, '+'); i >= 0 {
		s = s[:i]
	}
	var pre []string
	if i := strings.IndexByte(s, '-'); i >= 0 {
		prePart := s[i+1:]
		s = s[:i]
		if prePart == "" {
			return frameworkSemver{}, false
		}
		pre = strings.Split(prePart, ".")
		for _, id := range pre {
			if id == "" || !validPrereleaseID(id) {
				return frameworkSemver{}, false
			}
		}
	}
	parts := strings.Split(s, ".")
	if len(parts) == 0 || len(parts) > 3 {
		return frameworkSemver{}, false
	}
	nums := [3]int{}
	for i, part := range parts {
		if part == "" {
			return frameworkSemver{}, false
		}
		for _, r := range part {
			if r < '0' || r > '9' {
				return frameworkSemver{}, false
			}
		}
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return frameworkSemver{}, false
		}
		nums[i] = n
	}
	return frameworkSemver{major: nums[0], minor: nums[1], patch: nums[2], pre: pre}, true
}

func validPrereleaseID(id string) bool {
	for _, r := range id {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '-' {
			continue
		}
		return false
	}
	return true
}

func compareFrameworkSemver(a, b frameworkSemver) int {
	for _, pair := range [][2]int{{a.major, b.major}, {a.minor, b.minor}, {a.patch, b.patch}} {
		if pair[0] < pair[1] {
			return -1
		}
		if pair[0] > pair[1] {
			return 1
		}
	}
	if len(a.pre) == 0 && len(b.pre) == 0 {
		return 0
	}
	if len(a.pre) == 0 {
		return 1
	}
	if len(b.pre) == 0 {
		return -1
	}
	for i := 0; i < len(a.pre) && i < len(b.pre); i++ {
		ai, aerr := strconv.Atoi(a.pre[i])
		bi, berr := strconv.Atoi(b.pre[i])
		aNum := aerr == nil && ai >= 0
		bNum := berr == nil && bi >= 0
		switch {
		case aNum && bNum:
			if ai < bi {
				return -1
			}
			if ai > bi {
				return 1
			}
		case aNum:
			return -1
		case bNum:
			return 1
		default:
			if a.pre[i] < b.pre[i] {
				return -1
			}
			if a.pre[i] > b.pre[i] {
				return 1
			}
		}
	}
	if len(a.pre) < len(b.pre) {
		return -1
	}
	if len(a.pre) > len(b.pre) {
		return 1
	}
	return 0
}

// CheckToolCompatibility 检查归档 tool.framework_version 是否可以由当前
// framework 版本读取/恢复（#766）。
//
// 规则：合法 semver 的 archive framework 高于 current 时 fail closed；
// 空值、dev、非法 semver 或无当前版本（库调用方未提供）保持兼容放行，
// 避免误拒历史归档或本地开发归档。
func CheckToolCompatibility(manifest Manifest, currentFramework string) error {
	archiveRaw := strings.TrimSpace(manifest.Tool.FrameworkVersion)
	currentRaw := strings.TrimSpace(currentFramework)
	if archiveRaw == "" || currentRaw == "" {
		return nil
	}
	if strings.EqualFold(archiveRaw, "dev") || strings.EqualFold(currentRaw, "dev") {
		return nil
	}
	archive, ok := parseFrameworkSemver(archiveRaw)
	if !ok {
		return nil
	}
	current, ok := parseFrameworkSemver(currentRaw)
	if !ok {
		return nil
	}
	if compareFrameworkSemver(archive, current) > 0 {
		return fmt.Errorf("%w: archive framework %s is newer than current framework %s; upgrade remilia or use a matching framework version",
			ErrIncompatibleFramework, archiveRaw, currentRaw)
	}
	return nil
}
