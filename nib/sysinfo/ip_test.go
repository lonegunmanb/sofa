package sysinfo

import (
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

// ipSeams lets a test drive the host-IP detection without touching the real routing table or
// the real NIC list. Every seam is restored by t.Cleanup, so these tests never run in parallel.
type ipSeams struct {
	routeFn  func() string
	ifacesFn func() ([]net.Interface, error)
	addrsFn  func(net.Interface) ([]net.Addr, error)
}

func stubIPSources(t *testing.T) *ipSeams {
	t.Helper()
	seams := &ipSeams{
		routeFn:  func() string { return "" },
		ifacesFn: func() ([]net.Interface, error) { return nil, nil },
		addrsFn:  func(net.Interface) ([]net.Addr, error) { return nil, nil },
	}
	origRoute, origPhysical, origInterfaces, origAddrs := defaultRouteIPv4Fn, physicalInterfaceIPFn, hostInterfaces, interfaceAddrs
	defaultRouteIPv4Fn = func() string { return seams.routeFn() }
	physicalInterfaceIPFn = func() string { return detectFirstPhysicalInterfaceIP() }
	hostInterfaces = func() ([]net.Interface, error) { return seams.ifacesFn() }
	interfaceAddrs = func(iface net.Interface) ([]net.Addr, error) { return seams.addrsFn(iface) }
	t.Cleanup(func() {
		defaultRouteIPv4Fn = origRoute
		physicalInterfaceIPFn = origPhysical
		hostInterfaces = origInterfaces
		interfaceAddrs = origAddrs
	})
	return seams
}

func ipNet(t *testing.T, cidr string) net.Addr {
	t.Helper()
	ip, network, err := net.ParseCIDR(cidr)
	if err != nil {
		t.Fatalf("ParseCIDR(%q): %v", cidr, err)
	}
	return &net.IPNet{IP: ip, Mask: network.Mask}
}

func TestNormalizeAdvertiseIP(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{name: "ipv4", in: "10.20.30.40", want: "10.20.30.40"},
		{name: "ipv6 trimmed", in: "  fd00::1  ", want: "fd00::1"},
		{name: "ipv4-mapped unmapped", in: "::ffff:10.0.0.7", want: "10.0.0.7"},
		{name: "empty", in: "", want: ""},
		{name: "blank", in: "   ", want: ""},
		{name: "garbage", in: "not-an-ip", wantErr: true},
		{name: "bad octet", in: "10.0.0.256", wantErr: true},
		{name: "host port", in: "10.0.0.1:8080", wantErr: true},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := NormalizeAdvertiseIP(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("NormalizeAdvertiseIP(%q) = %q, want an error", tc.in, got)
				}
				if !strings.Contains(err.Error(), "parse IP address") {
					t.Fatalf("error %v must mention parse IP address", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("NormalizeAdvertiseIP(%q): %v", tc.in, err)
			}
			if got != tc.want {
				t.Fatalf("NormalizeAdvertiseIP(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestIsVirtualInterfaceName(t *testing.T) {
	t.Parallel()

	virtual := []string{
		"lo", "docker0", "podman0", "cni0", "flannel.1", "br-abc123",
		"veth1234", "virbr0", "cali123", "cilium_host",
	}
	for _, name := range virtual {
		if !isVirtualInterfaceName(name) {
			t.Fatalf("isVirtualInterfaceName(%q) = false, want true", name)
		}
	}
	physical := []string{"eth0", "en0", "eno1", "wlan0", "longhaul0"}
	for _, name := range physical {
		if isVirtualInterfaceName(name) {
			t.Fatalf("isVirtualInterfaceName(%q) = true, want false", name)
		}
	}
}

func TestIPAddress_PrefersDefaultRoute(t *testing.T) {
	seams := stubIPSources(t)
	seams.routeFn = func() string { return "192.0.2.10" }
	seams.ifacesFn = func() ([]net.Interface, error) {
		t.Fatal("the interface scan must not run when the default route answers")
		return nil, errors.New("unreachable")
	}

	got, err := defaultHostReader{}.IPAddress()
	if err != nil {
		t.Fatalf("IPAddress: %v", err)
	}
	if got != "192.0.2.10" {
		t.Fatalf("IPAddress = %q, want %q", got, "192.0.2.10")
	}
}

func TestIPAddress_FallsBackToPhysicalInterfaceAndFiltersVirtual(t *testing.T) {
	seams := stubIPSources(t)
	interfaces := []net.Interface{
		{Index: 1, Name: "lo", Flags: net.FlagUp | net.FlagLoopback},
		{Index: 2, Name: "docker0", Flags: net.FlagUp},
		{Index: 3, Name: "vethabc", Flags: net.FlagUp},
		{Index: 4, Name: "eth0", Flags: net.FlagUp},
	}
	seams.ifacesFn = func() ([]net.Interface, error) { return interfaces, nil }
	seams.addrsFn = func(iface net.Interface) ([]net.Addr, error) {
		switch iface.Name {
		case "docker0":
			return []net.Addr{ipNet(t, "172.17.0.1/16")}, nil
		case "vethabc":
			return []net.Addr{ipNet(t, "172.18.0.2/16")}, nil
		case "eth0":
			return []net.Addr{ipNet(t, "10.0.1.5/24")}, nil
		default:
			return []net.Addr{ipNet(t, "127.0.0.1/8")}, nil
		}
	}

	got, err := defaultHostReader{}.IPAddress()
	if err != nil {
		t.Fatalf("IPAddress: %v", err)
	}
	if got != "10.0.1.5" {
		t.Fatalf("IPAddress = %q, want the physical NIC address %q", got, "10.0.1.5")
	}
}

func TestIPAddress_PrefersIPv4OverIPv6(t *testing.T) {
	seams := stubIPSources(t)
	seams.ifacesFn = func() ([]net.Interface, error) {
		return []net.Interface{{Index: 1, Name: "eth0", Flags: net.FlagUp}}, nil
	}
	seams.addrsFn = func(net.Interface) ([]net.Addr, error) {
		return []net.Addr{
			ipNet(t, "fe80::1/64"),
			ipNet(t, "2001:db8::5/64"),
			ipNet(t, "10.0.2.9/24"),
		}, nil
	}

	got, err := defaultHostReader{}.IPAddress()
	if err != nil {
		t.Fatalf("IPAddress: %v", err)
	}
	if got != "10.0.2.9" {
		t.Fatalf("IPAddress = %q, want the IPv4 address %q", got, "10.0.2.9")
	}
}

func TestIPAddress_PrefersIPv4AcrossInterfaces(t *testing.T) {
	seams := stubIPSources(t)
	// An IPv6-only NIC is listed first: preferring IPv4 has to span the whole host, not just
	// the address list of whichever NIC happens to come first.
	seams.ifacesFn = func() ([]net.Interface, error) {
		return []net.Interface{
			{Index: 1, Name: "eth0", Flags: net.FlagUp},
			{Index: 2, Name: "eth1", Flags: net.FlagUp},
		}, nil
	}
	seams.addrsFn = func(iface net.Interface) ([]net.Addr, error) {
		switch iface.Name {
		case "eth0":
			return []net.Addr{ipNet(t, "fd00::5/64")}, nil
		case "eth1":
			return []net.Addr{ipNet(t, "10.0.5.7/24")}, nil
		}
		return nil, nil
	}

	got, err := defaultHostReader{}.IPAddress()
	if err != nil {
		t.Fatalf("IPAddress: %v", err)
	}
	if got != "10.0.5.7" {
		t.Fatalf("IPAddress = %q, want the later NIC's IPv4 address %q", got, "10.0.5.7")
	}
}

func TestIPAddress_FallsBackToIPv6WhenNoIPv4(t *testing.T) {
	seams := stubIPSources(t)
	seams.ifacesFn = func() ([]net.Interface, error) {
		return []net.Interface{{Index: 1, Name: "eth0", Flags: net.FlagUp}}, nil
	}
	seams.addrsFn = func(net.Interface) ([]net.Addr, error) {
		return []net.Addr{ipNet(t, "fe80::1/64"), ipNet(t, "2001:db8::5/64")}, nil
	}

	got, err := defaultHostReader{}.IPAddress()
	if err != nil {
		t.Fatalf("IPAddress: %v", err)
	}
	if got != "2001:db8::5" {
		t.Fatalf("IPAddress = %q, want %q", got, "2001:db8::5")
	}
}

func TestIPAddress_ErrorsWhenOnlyLoopbackOrVirtual(t *testing.T) {
	seams := stubIPSources(t)
	seams.ifacesFn = func() ([]net.Interface, error) {
		return []net.Interface{
			{Index: 1, Name: "lo", Flags: net.FlagUp | net.FlagLoopback},
			{Index: 2, Name: "docker0", Flags: net.FlagUp},
			{Index: 3, Name: "eth1", Flags: net.FlagLoopback},
		}, nil
	}
	seams.addrsFn = func(net.Interface) ([]net.Addr, error) {
		return []net.Addr{ipNet(t, "127.0.0.1/8"), ipNet(t, "172.17.0.1/16")}, nil
	}

	got, err := defaultHostReader{}.IPAddress()
	if got != "" {
		t.Fatalf("IPAddress = %q, want empty", got)
	}
	if err == nil || !strings.Contains(err.Error(), "no non-loopback host IP") {
		t.Fatalf("IPAddress error = %v, want a no-non-loopback-host-IP error", err)
	}
}

// fakeUDPConn is a net.Conn whose only meaningful method is LocalAddr, so the default-route
// probe can be exercised without opening a real socket. It records any Write attempt and every
// Close so the no-packet / always-close contract is observable.
type fakeUDPConn struct {
	local  net.Addr
	writes int
	closes int
}

func (c *fakeUDPConn) Read([]byte) (int, error) { return 0, errors.New("not implemented") }
func (c *fakeUDPConn) Write([]byte) (int, error) {
	c.writes++
	return 0, errors.New("must never transmit")
}
func (c *fakeUDPConn) Close() error                     { c.closes++; return nil }
func (c *fakeUDPConn) LocalAddr() net.Addr              { return c.local }
func (c *fakeUDPConn) RemoteAddr() net.Addr             { return nil }
func (c *fakeUDPConn) SetDeadline(time.Time) error      { return nil }
func (c *fakeUDPConn) SetReadDeadline(time.Time) error  { return nil }
func (c *fakeUDPConn) SetWriteDeadline(time.Time) error { return nil }

func TestDefaultRouteIPv4UsesDialSeam(t *testing.T) {
	origDial := defaultRouteDial
	t.Cleanup(func() { defaultRouteDial = origDial })

	var network, address string
	var timeout time.Duration
	var conns []*fakeUDPConn
	defaultRouteDial = func(n, a string, d time.Duration) (net.Conn, error) {
		c := &fakeUDPConn{local: &net.UDPAddr{IP: net.ParseIP("192.0.2.7")}}
		conns = append(conns, c)
		network, address, timeout = n, a, d
		return c, nil
	}

	if got := defaultRouteIPv4(); got != "192.0.2.7" {
		t.Fatalf("defaultRouteIPv4 = %q, want %q", got, "192.0.2.7")
	}
	if network != "udp4" || address != "1.1.1.1:80" {
		t.Fatalf("dial = %s %s, want udp4 1.1.1.1:80", network, address)
	}
	if timeout != 200*time.Millisecond {
		t.Fatalf("dial timeout = %s, want 200ms", timeout)
	}
	// Resolving a kernel route never transmits, and the socket is always released.
	if conns[0].writes != 0 {
		t.Fatalf("defaultRouteIPv4 wrote %d times, want 0 (a UDP dial only resolves a route)", conns[0].writes)
	}
	if conns[0].closes != 1 {
		t.Fatalf("defaultRouteIPv4 closed the socket %d times, want exactly 1", conns[0].closes)
	}

	// A dial failure is an offline host, not an error the caller has to handle.
	defaultRouteDial = func(string, string, time.Duration) (net.Conn, error) {
		return nil, errors.New("network is unreachable")
	}
	if got := defaultRouteIPv4(); got != "" {
		t.Fatalf("defaultRouteIPv4 on dial failure = %q, want empty", got)
	}

	// A loopback LocalAddr can never be the machine's primary address, and the socket is
	// still released on that path.
	var rejected []*fakeUDPConn
	defaultRouteDial = func(string, string, time.Duration) (net.Conn, error) {
		c := &fakeUDPConn{local: &net.UDPAddr{IP: net.ParseIP("127.0.0.1")}}
		rejected = append(rejected, c)
		return c, nil
	}
	if got := defaultRouteIPv4(); got != "" {
		t.Fatalf("defaultRouteIPv4 on loopback local addr = %q, want empty", got)
	}
	if rejected[0].writes != 0 {
		t.Fatalf("defaultRouteIPv4 wrote %d times on the rejected path, want 0", rejected[0].writes)
	}
	if rejected[0].closes != 1 {
		t.Fatalf("defaultRouteIPv4 closed the socket %d times on the rejected path, want exactly 1", rejected[0].closes)
	}
}

// A non-UDP LocalAddr cannot carry a source IP, so FR-003's *net.UDPAddr assertion must reject it
// rather than reading an address off whatever type the connection happens to return.
func TestDefaultRouteIPv4RejectsNonUDPLocalAddr(t *testing.T) {
	origDial := defaultRouteDial
	t.Cleanup(func() { defaultRouteDial = origDial })

	seams := stubIPSources(t)
	seams.ifacesFn = func() ([]net.Interface, error) {
		return []net.Interface{{Index: 1, Name: "eth0", Flags: net.FlagUp}}, nil
	}
	seams.addrsFn = func(net.Interface) ([]net.Addr, error) {
		return []net.Addr{ipNet(t, "10.0.6.9/24")}, nil
	}

	var conns []*fakeUDPConn
	defaultRouteDial = func(string, string, time.Duration) (net.Conn, error) {
		// Same shape as a UDP address, but the wrong concrete type.
		c := &fakeUDPConn{local: &net.TCPAddr{IP: net.ParseIP("192.0.2.7"), Port: 443}}
		conns = append(conns, c)
		return c, nil
	}

	if got := defaultRouteIPv4(); got != "" {
		t.Fatalf("defaultRouteIPv4 with a *net.TCPAddr LocalAddr = %q, want empty", got)
	}
	if len(conns) != 1 {
		t.Fatalf("defaultRouteDial calls = %d, want 1", len(conns))
	}
	if conns[0].writes != 0 {
		t.Fatalf("defaultRouteIPv4 wrote %d times, want 0", conns[0].writes)
	}
	if conns[0].closes != 1 {
		t.Fatalf("defaultRouteIPv4 closed the socket %d times, want exactly 1", conns[0].closes)
	}

	// A rejected route is not fatal: IPAddress still resolves the host from the NIC scan.
	got, err := defaultHostReader{}.IPAddress()
	if err != nil {
		t.Fatalf("IPAddress: %v", err)
	}
	if got != "10.0.6.9" {
		t.Fatalf("IPAddress = %q, want the interface address %q", got, "10.0.6.9")
	}
}

func TestIsUsableIPRejectsRequiredFamilies(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		ip   string
		want bool
	}{
		{name: "routable ipv4", ip: "10.0.0.11", want: true},
		{name: "global ipv6", ip: "2001:db8::5", want: true},
		{name: "unspecified ipv4", ip: "0.0.0.0", want: false},
		{name: "unspecified ipv6", ip: "::", want: false},
		{name: "loopback ipv4", ip: "127.0.0.1", want: false},
		{name: "loopback ipv6", ip: "::1", want: false},
		{name: "link-local unicast ipv4", ip: "169.254.10.1", want: false},
		{name: "link-local unicast ipv6", ip: "fe80::1", want: false},
		{name: "link-local multicast ipv4", ip: "224.0.0.251", want: false},
		{name: "link-local multicast ipv6", ip: "ff02::fb", want: false},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := isUsableIP(net.ParseIP(tc.ip)); got != tc.want {
				t.Fatalf("isUsableIP(%q) = %t, want %t", tc.ip, got, tc.want)
			}
		})
	}

	// Malformed and nil input has no usable form at all.
	if isUsableIP(nil) {
		t.Fatal("isUsableIP(nil) = true, want false")
	}
	if isUsableIP(net.IP{1, 2, 3}) {
		t.Fatal("isUsableIP(malformed) = true, want false")
	}
}

func TestIPAddress_SkipsDownInterfaceWithoutLoopback(t *testing.T) {
	seams := stubIPSources(t)
	seams.ifacesFn = func() ([]net.Interface, error) {
		return []net.Interface{
			// A down NIC holding a perfectly usable non-loopback address proves the FlagUp
			// filter stands alone instead of piggybacking on the loopback filter.
			{Index: 1, Name: "eth9", Flags: 0},
			{Index: 2, Name: "eth0", Flags: net.FlagUp},
		}, nil
	}
	seams.addrsFn = func(iface net.Interface) ([]net.Addr, error) {
		if iface.Name == "eth9" {
			return []net.Addr{ipNet(t, "10.9.9.9/24")}, nil
		}
		return []net.Addr{ipNet(t, "10.0.3.7/24")}, nil
	}

	got, err := defaultHostReader{}.IPAddress()
	if err != nil {
		t.Fatalf("IPAddress: %v", err)
	}
	if got != "10.0.3.7" {
		t.Fatalf("IPAddress = %q, want the up NIC address %q, not the down NIC address", got, "10.0.3.7")
	}
}

func TestIPAddress_SkipsUpLoopbackFlaggedInterface(t *testing.T) {
	seams := stubIPSources(t)
	seams.ifacesFn = func() ([]net.Interface, error) {
		return []net.Interface{
			// A *named* loopback NIC (not "lo", so the virtual-name filter cannot mask it)
			// that is up and carries a routable address: only the FlagLoopback check can
			// reject it.
			{Index: 1, Name: "eth7", Flags: net.FlagUp | net.FlagLoopback},
			{Index: 2, Name: "eth0", Flags: net.FlagUp},
		}, nil
	}
	seams.addrsFn = func(iface net.Interface) ([]net.Addr, error) {
		if iface.Name == "eth7" {
			return []net.Addr{ipNet(t, "172.20.0.1/16")}, nil
		}
		return []net.Addr{ipNet(t, "10.0.4.8/24")}, nil
	}

	got, err := defaultHostReader{}.IPAddress()
	if err != nil {
		t.Fatalf("IPAddress: %v", err)
	}
	if got != "10.0.4.8" {
		t.Fatalf("IPAddress = %q, want the physical NIC address %q, not the loopback-flagged NIC", got, "10.0.4.8")
	}
}
