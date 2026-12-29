package main

import (
	"context"
	"encoding/hex"
	"fmt"
	"net"
	"strings"
)

const appDiscoveryPort = 45128

func appLocalIPv4(ip net.IP) bool {
	return ip.To4() != nil && (ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLoopback())
}

func appLANIP(nearby ...net.IP) net.IP {
	var subnets []*net.IPNet
	interfaces, _ := net.Interfaces()
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addresses, _ := iface.Addrs()
		for _, address := range addresses {
			if subnet, ok := address.(*net.IPNet); ok && appLocalIPv4(subnet.IP) && !subnet.IP.IsLoopback() {
				subnets = append(subnets, subnet)
			}
		}
	}
	for _, peer := range nearby {
		if !appLocalIPv4(peer) || peer.IsLoopback() {
			continue
		}
		for _, subnet := range subnets {
			if subnet.Contains(peer) {
				return subnet.IP
			}
		}
	}
	// A connected UDP socket lets the route table choose an interface without sending a packet.
	if socket, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 9}); err == nil {
		ip := socket.LocalAddr().(*net.UDPAddr).IP
		socket.Close()
		if ip.IsPrivate() {
			return ip
		}
	}
	for _, subnet := range subnets {
		if subnet.IP.IsPrivate() {
			return subnet.IP
		}
	}
	if len(subnets) > 0 {
		return subnets[0].IP
	}
	return net.IPv4(127, 0, 0, 1)
}

func serveAppDiscovery(ctx context.Context, socket *net.UDPConn, pin string, httpsPort int) {
	stop := context.AfterFunc(ctx, func() { socket.Close() })
	defer stop()
	defer socket.Close()
	var packet [192]byte
	for {
		n, peer, err := socket.ReadFromUDP(packet[:])
		if err != nil {
			return
		}
		if n == len(packet) || !appLocalIPv4(peer.IP) {
			continue
		}
		words := strings.Fields(string(packet[:n]))
		if len(words) != 4 || words[0] != "COLLECTOR_GATEWAY_DISCOVER" || words[1] != "1" || words[2] != pin || len(words[3]) != 32 {
			continue
		}
		if _, err := hex.DecodeString(words[3]); err != nil {
			continue
		}
		reply := fmt.Sprintf("COLLECTOR_GATEWAY 1 %s %s %d", pin, words[3], httpsPort)
		socket.WriteToUDP([]byte(reply), peer)
	}
}
