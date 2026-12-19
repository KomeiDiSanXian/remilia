// Package configcheck 提供配置拓扑冲突检测的共享逻辑：监听地址规范化与
// 冲突判定、以及 per-account 数据目录的重叠/嵌套判定。
//
// 配置解析（internal/app）与 doctor 投影检查共用这里的规则，避免 --check、
// 启动与 doctor 对同一份配置给出不一致结论。
package configcheck

import (
	"net"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Listener 是一个会实际绑定监听的地址及其配置来源路径。
type Listener struct {
	Owner   string
	Address string
}

// ListenCollision 表示两个监听地址会在同一端口上冲突。
type ListenCollision struct {
	First  Listener
	Second Listener
	Port   int
}

// DirTarget 是一个本地数据目录及其账号/字段所有权。
type DirTarget struct {
	Owner  string
	Field  string
	Path   string
	Normal string
}

// DirCollision 表示两个数据目录相同或存在父子嵌套关系。
type DirCollision struct {
	First    DirTarget
	Second   DirTarget
	Relation string // same | nested
}

// FindListenCollisions 返回规范化后会冲突的监听地址对；保持输入顺序，结果确定。
func FindListenCollisions(listeners []Listener) []ListenCollision {
	parsed := make([]parsedListener, 0, len(listeners))
	for _, listener := range listeners {
		address := strings.TrimSpace(listener.Address)
		if address == "" {
			continue
		}
		host, port, ok := parseListen(address)
		if !ok || port == 0 {
			// 端口 0 由内核分配临时端口，两个监听不会互相占用同一端口。
			continue
		}
		parsed = append(parsed, parsedListener{
			listener: Listener{Owner: listener.Owner, Address: address},
			host:     host,
			port:     port,
		})
	}
	var out []ListenCollision
	for i := 0; i < len(parsed); i++ {
		for j := i + 1; j < len(parsed); j++ {
			a, b := parsed[i], parsed[j]
			if a.port != b.port {
				continue
			}
			if !hostsOverlap(a.host, b.host) {
				continue
			}
			out = append(out, ListenCollision{
				First:  a.listener,
				Second: b.listener,
				Port:   a.port,
			})
		}
	}
	return out
}

type parsedListener struct {
	listener Listener
	host     string
	port     int
}

func parseListen(raw string) (host string, port int, ok bool) {
	host, portRaw, err := net.SplitHostPort(raw)
	if err != nil {
		return "", 0, false
	}
	port, err = strconv.Atoi(portRaw)
	if err != nil || port < 0 || port > 65535 {
		return "", 0, false
	}
	host = strings.ToLower(strings.TrimSpace(host))
	if zone := strings.LastIndexByte(host, '%'); zone >= 0 {
		// 去掉 IPv6 zone（fe80::1%eth0）后再比较地址；不同 zone 的同一链路本地
		// 地址仍按 IP 比较会保守判为冲突。
		host = host[:zone]
	}
	return host, port, true
}

func hostsOverlap(a, b string) bool {
	if isWildcardHost(a) || isWildcardHost(b) {
		// 空 host、0.0.0.0、:: 会绑定所有接口，与同端口任意具体地址冲突。
		return true
	}
	if a == "localhost" || b == "localhost" {
		return isLoopbackAlias(a) && isLoopbackAlias(b)
	}
	ipA, ipB := net.ParseIP(a), net.ParseIP(b)
	if ipA != nil && ipB != nil {
		return ipA.Equal(ipB)
	}
	if ipA != nil || ipB != nil {
		// IP 与无法在本地解析的主机名不做 DNS 解析，避免校验产生网络依赖；
		// 仅有 localhost 被视为已知的本地回环别名（上面已处理）。
		return false
	}
	// 两个主机名仅做大小写不敏感的字面比较；DNS 别名不在静态校验范围内。
	return a == b
}

func isWildcardHost(host string) bool {
	if host == "" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsUnspecified()
}

func isLoopbackAlias(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.Equal(net.IPv4(127, 0, 0, 1)) || ip.Equal(net.IPv6loopback)
}

// NewDirTarget 构造一个带规范化路径的目录目标。
func NewDirTarget(owner, field, raw string) DirTarget {
	return DirTarget{
		Owner:  owner,
		Field:  field,
		Path:   strings.TrimSpace(raw),
		Normal: NormalizeDirPath(raw),
	}
}

// FindDirCollisions 返回相同或嵌套重叠的目录对；空路径忽略，结果保持输入顺序。
func FindDirCollisions(targets []DirTarget) []DirCollision {
	normalized := make([]DirTarget, 0, len(targets))
	for _, target := range targets {
		if target.Normal == "" {
			target.Normal = NormalizeDirPath(target.Path)
		}
		if target.Normal == "" {
			continue
		}
		normalized = append(normalized, target)
	}
	var out []DirCollision
	for i := 0; i < len(normalized); i++ {
		for j := i + 1; j < len(normalized); j++ {
			a, b := normalized[i], normalized[j]
			relation := pathRelation(a.Normal, b.Normal)
			if relation == "" {
				continue
			}
			out = append(out, DirCollision{First: a, Second: b, Relation: relation})
		}
	}
	return out
}

// NormalizeDirPath 将路径规范化为可跨平台比较的形式。
//
// 规则：
//   - 修剪首尾空白，统一把 \ 视为分隔符（覆盖 Windows 配置在任意平台上的校验）；
//   - 折叠 "."/".." 与重复分隔符；
//   - Windows 盘符/UNC 路径按 Windows 语义大小写不敏感；宿主机为 Windows 时
//     所有路径大小写不敏感，Linux 上普通 POSIX 路径保持大小写敏感；
//   - 相对路径解析为基于当前工作目录的绝对路径，与运行期打开目录的位置一致。
func NormalizeDirPath(raw string) string {
	p := strings.TrimSpace(raw)
	if p == "" {
		return ""
	}
	p = strings.ReplaceAll(p, `\`, `/`)
	if isWindowsDrivePath(p) {
		drive := strings.ToLower(p[:2])
		return drive + strings.ToLower(cleanSlashPath(p[2:]))
	}
	if strings.HasPrefix(p, "//") {
		// UNC \\server\share\dir：Windows 语义下大小写不敏感。
		return strings.ToLower(cleanSlashPath(p))
	}
	if strings.HasPrefix(p, "/") {
		cleaned := cleanSlashPath(p)
		if runtime.GOOS == "windows" {
			return strings.ToLower(cleaned)
		}
		return cleaned
	}
	if abs, err := filepath.Abs(filepath.FromSlash(p)); err == nil {
		cleaned := filepath.ToSlash(filepath.Clean(abs))
		if runtime.GOOS == "windows" {
			return strings.ToLower(cleaned)
		}
		return cleaned
	}
	cleaned := cleanSlashPath(p)
	if runtime.GOOS == "windows" {
		return strings.ToLower(cleaned)
	}
	return cleaned
}

func isWindowsDrivePath(p string) bool {
	if len(p) < 3 || p[1] != ':' || p[2] != '/' {
		return false
	}
	c := p[0]
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func cleanSlashPath(p string) string {
	cleaned := path.Clean(p)
	if cleaned == "." {
		return ""
	}
	return cleaned
}

// PathsOverlap 报告两个目录路径是否相同或互为父子目录。
func PathsOverlap(a, b string) bool {
	return pathRelation(NormalizeDirPath(a), NormalizeDirPath(b)) != ""
}

func pathRelation(a, b string) string {
	if a == "" || b == "" {
		return ""
	}
	if a == b {
		return "same"
	}
	if isDescendant(a, b) || isDescendant(b, a) {
		return "nested"
	}
	return ""
}

func isDescendant(parent, child string) bool {
	if strings.HasSuffix(parent, "/") {
		return strings.HasPrefix(child, parent)
	}
	return strings.HasPrefix(child, parent+"/")
}
