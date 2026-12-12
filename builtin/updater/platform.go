package updater

import (
	"runtime"
	"runtime/debug"
	"strings"
)

// expectedAssetName 按 .goreleaser.yaml 的 name_template 计算当前平台资产名：
//
//	remilia_<Title OS>_<x86_64|arm64|armv7>.{tar.gz|zip}
func expectedAssetName(goos, goarch, goarm string) string {
	osPart := titleOS(goos)
	arch := goarch
	switch goarch {
	case "amd64":
		arch = "x86_64"
	case "386":
		arch = "i386"
	case "arm":
		if goarm == "" {
			goarm = "7"
		}
		arch = "armv" + goarm
	}
	name := "remilia_" + osPart + "_" + arch
	if goos == "windows" {
		return name + ".zip"
	}
	return name + ".tar.gz"
}

func titleOS(goos string) string {
	if goos == "" {
		return ""
	}
	return strings.ToUpper(goos[:1]) + goos[1:]
}

func expectedBinaryName(goos string) string {
	if goos == "windows" {
		return "remilia.exe"
	}
	return "remilia"
}

// goarm 返回构建时的 GOARM（runtime.GOARM 未导出，从 build info 读取）。
func goarm() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "GOARM" {
				return setting.Value
			}
		}
	}
	return ""
}

// currentAssetName 是当前运行平台的发布资产名。
func currentAssetName() string {
	return expectedAssetName(runtime.GOOS, runtime.GOARCH, goarm())
}

func isWindowsRuntime() bool { return runtime.GOOS == "windows" }
