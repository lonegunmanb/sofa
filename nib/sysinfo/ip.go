package sysinfo

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"
)

// IPReader is the optional companion interface to HostReader. A reader that can report the
// host's primary address is consulted by Probe; a reader that cannot never triggers real host
// probing, so injected fakes stay deterministic.
type IPReader interface {
	IPAddress() (string, error)
}

const (
	defaultRouteProbeTarget  = "1.1.1.1:80"
	defaultRouteProbeTimeout = 200 * time.Millisecond
)

// Seams keep host-IP detection testable without touching the real routing table or NIC list.
var (
	defaultRouteIPv4Fn    = defaultRouteIPv4
	physicalInterfaceIPFn = detectFirstPhysicalInterfaceIP
	hostInterfaces        = net.Interfaces
	interfaceAddrs        = func(iface net.Interface) ([]net.Addr, error) { return iface.Addrs() }
	defaultRouteDial      = func(network, address string, timeout time.Duration) (net.Conn, error) {
		return net.DialTimeout(network, address, timeout)
	}
)

// virtualInterfacePrefixes are the container/VM bridge, overlay, and loopback interface families
// that never carry the address a human should see in the fleet view.
var virtualInterfacePrefixes = []string{
	"lo", "docker", "podman", "cni", "flannel", "br-", "veth", "virbr", "cali", "cilium",
}

// isVirtualInterfaceName reports whether name belongs to a virtual interface family. "lo" is an
// exact match so a future physical "longhaul0" is not mistaken for loopback.
func isVirtualInterfaceName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" || lower == "lo" {
		return true
	}
	for _, prefix := range virtualInterfacePrefixes {
		if prefix == "lo" {
			continue
		}
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// IPAddress returns the host's primary address: the kernel-selected source address of the
// default route first, then the first physical NIC address, then IPv6 before giving up.
func (defaultHostReader) IPAddress() (string, error) {
	if ip := defaultRouteIPv4Fn(); ip != "" {
		return ip, nil
	}
	if ip := physicalInterfaceIPFn(); ip != "" {
		return ip, nil
	}
	return "", errors.New("no non-loopback host IP found")
}

// defaultRouteIPv4 asks the kernel which source address it would use to reach the internet. The
// UDP "connect" only resolves a route — no packet is ever sent — so this works offline and needs
// no privileges, and it beats interface ordering on multi-homed hosts.
func defaultRouteIPv4() string {
	conn, err := defaultRouteDial("udp4", defaultRouteProbeTarget, defaultRouteProbeTimeout)
	if err != nil {
		return ""
	}
	defer func() { _ = conn.Close() }()

	udpAddr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok {
		return ""
	}
	ip, ok := canonicalIP(udpAddr.IP)
	if !ok {
		return ""
	}
	return ip
}

// detectFirstPhysicalInterfaceIP scans real NICs, skipping down, loopback, and virtual
// interfaces, and prefers IPv4 over any IPv6 fallback.
func detectFirstPhysicalInterfaceIP() string {
	interfaces, err := hostInterfaces()
	if err != nil {
		return ""
	}

	fallbackIPv6 := ""
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		if isVirtualInterfaceName(iface.Name) {
			continue
		}
		addrs, err := interfaceAddrs(iface)
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch value := addr.(type) {
			case *net.IPNet:
				ip = value.IP
			case *net.IPAddr:
				ip = value.IP
			}
			canonical, ok := canonicalIP(ip)
			if !ok {
				continue
			}
			if ip.To4() != nil {
				return canonical
			}
			if fallbackIPv6 == "" {
				fallbackIPv6 = canonical
			}
		}
	}
	return fallbackIPv6
}

// isUsableIP rejects addresses that can never identify the host on the network.
func isUsableIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.To4() == nil && ip.To16() == nil {
		return false
	}
	if ip.IsUnspecified() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return false
	}
	return true
}

// canonicalIP normalizes a usable address to its canonical textual form.
func canonicalIP(ip net.IP) (string, bool) {
	if !isUsableIP(ip) {
		return "", false
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return ip.String(), true
	}
	return addr.Unmap().String(), true
}

// NormalizeAdvertiseIP validates an operator-supplied address. Blank input means "not
// configured" and is not an error; anything unparsable is.
func NormalizeAdvertiseIP(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	addr, err := netip.ParseAddr(trimmed)
	if err != nil {
		return "", fmt.Errorf("parse IP address: %w", err)
	}
	return addr.Unmap().String(), nil
}
