package runner

import (
	"net"
	"strconv"
	"strings"

	"github.com/watchools/worker/internal/cloud"
)

// nic is the part of a network interface endpoint selection reads.
type nic struct {
	name         string
	up           bool
	loopback     bool
	pointToPoint bool // a tunnel (a VPN), never the home LAN
	addrs        []net.Addr
}

// endpoints is what the worker reports on poll: its LAN endpoints, then the
// remote https endpoint while it is reachable, which for a tunnel means
// cloudflared reads ready and for the owner's reverse proxy means always.
func (r *Runner) endpoints() []cloud.Endpoint {
	endpoints := lanEndpoints(r.config.Advertise, r.port)

	host := r.currentRemoteHost()
	if host == "" || (r.viaTunnel && !r.tunnel.Ready()) {
		return endpoints
	}

	return append(endpoints, cloud.Endpoint{
		Transport: cloud.TransportRemote,
		URL:       "https://" + host,
	})
}

// lanEndpoints is the LAN part of the poll's endpoints: exactly advertise when
// set, else one http URL on port per private IPv4 of this machine.
func lanEndpoints(advertise string, port int) []cloud.Endpoint {
	if advertise != "" {
		return []cloud.Endpoint{
			{Transport: cloud.TransportLAN, URL: "http://" + advertise},
		}
	}

	endpoints := []cloud.Endpoint{}
	for _, ip := range selectAddresses(interfaces()) {
		endpoints = append(endpoints, cloud.Endpoint{
			Transport: cloud.TransportLAN,
			URL:       "http://" + net.JoinHostPort(ip, strconv.Itoa(port)),
		})
	}

	return endpoints
}

// interfaces reads this machine's interfaces. A failure to list them gives
// none: the worker then reports no endpoint and keeps polling, and the next
// poll lists them again.
func interfaces() []nic {
	listed, err := net.Interfaces()
	if err != nil {
		return nil
	}

	nics := make([]nic, 0, len(listed))
	for _, iface := range listed {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}

		nics = append(nics, nic{
			name:         iface.Name,
			up:           iface.Flags&net.FlagUp != 0,
			loopback:     iface.Flags&net.FlagLoopback != 0,
			pointToPoint: iface.Flags&net.FlagPointToPoint != 0,
			addrs:        addrs,
		})
	}

	return nics
}

// virtualPrefixes are the interface name prefixes of container bridges,
// virtual machine switches and VPN tunnels. A host-network container shares
// the host's namespace, so these show up beside the real NIC and carry a
// private address no phone on the LAN can reach.
var virtualPrefixes = []string{
	"docker", "br-", "veth", "virbr", "lxcbr", "lxdbr", "podman", "cni", "flannel", "cali", "cilium", "kube",
	"vmnet", "vboxnet", "vethernet", "utun", "tun", "tap", "wg", "tailscale", "zt", "awdl", "llw", "anpi",
	"bridge",
}

// isVirtual matches case-insensitively: Hyper-V names its adapters
// "vEthernet (...)".
func isVirtual(name string) bool {
	lowered := strings.ToLower(name)

	for _, prefix := range virtualPrefixes {
		if strings.HasPrefix(lowered, prefix) {
			return true
		}
	}

	return false
}

// selectAddresses keeps the private IPv4 addresses (10/8, 172.16/12,
// 192.168/16) of up, non-loopback interfaces that are neither virtual nor
// point-to-point, wired and Wi-Fi interfaces (en*, eth*) first, each group
// in interface order.
//
// A host whose LAN address sits on a bridge (a Hyper-V external switch, a
// Linux `bridge0` shared with VMs) has only virtual names, so when the filter
// leaves nothing the virtual interfaces are read too rather than reporting no
// address at all.
func selectAddresses(nics []nic) []string {
	if addresses := privateAddresses(nics, false); len(addresses) > 0 {
		return addresses
	}

	return privateAddresses(nics, true)
}

// privateAddresses is selectAddresses' walk, reading virtual interfaces only
// when withVirtual is set.
func privateAddresses(nics []nic, withVirtual bool) []string {
	var preferred, others []string

	for _, iface := range nics {
		if !iface.up || iface.loopback || iface.pointToPoint || (!withVirtual && isVirtual(iface.name)) {
			continue
		}

		for _, addr := range iface.addrs {
			network, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}

			ip := network.IP.To4()
			if ip == nil || !ip.IsPrivate() {
				continue
			}

			if strings.HasPrefix(iface.name, "en") || strings.HasPrefix(iface.name, "eth") {
				preferred = append(preferred, ip.String())
			} else {
				others = append(others, ip.String())
			}
		}
	}

	return append(preferred, others...)
}
