package server

import (
	"context"
	"net/http"
	"net/netip"
	"strings"
)

// clientIPKey is the context key for the client's IP address.
type clientIPKey struct{}

// ClientIP returns the client address that the request middleware worked
// out (see resolveClientIP). It is the zero Addr outside a request.
func ClientIP(ctx context.Context) netip.Addr {
	var addr netip.Addr
	addr, _ = ctx.Value(clientIPKey{}).(netip.Addr)
	return addr
}

// resolveClientIP works out who really sent a request.
//
// X-Forwarded-For is only believed when the direct peer (remoteAddr) is one
// of the trusted reverse proxies. Then the list is read from the right
// (the hop the proxy added) to the left, skipping further trusted proxies;
// the first untrusted address is the client. Everything to the left of it
// was written by the client and could be forged, so it is ignored.
func resolveClientIP(remoteAddr string, forwardedFor []string, trusted []netip.Prefix) netip.Addr {
	var peer netip.Addr
	var addrPort netip.AddrPort
	var err error
	addrPort, err = netip.ParseAddrPort(remoteAddr)
	if err == nil {
		peer = addrPort.Addr().Unmap()
	} else {
		peer, err = netip.ParseAddr(remoteAddr)
		if err != nil {
			return netip.Addr{}
		}
		peer = peer.Unmap()
	}
	if !isTrusted(peer, trusted) || len(forwardedFor) == 0 {
		return peer
	}

	var hops []string
	for _, line := range forwardedFor {
		hops = append(hops, strings.Split(line, ",")...)
	}
	var current netip.Addr = peer
	for index := len(hops) - 1; index >= 0; index-- {
		var hop netip.Addr
		hop, err = netip.ParseAddr(strings.TrimSpace(hops[index]))
		if err != nil {
			// A broken entry: stop at the last address we could trust.
			return current
		}
		hop = hop.Unmap()
		if !isTrusted(hop, trusted) {
			return hop
		}
		current = hop
	}
	return current
}

// isTrusted reports whether addr is inside one of the trusted ranges.
func isTrusted(addr netip.Addr, trusted []netip.Prefix) bool {
	for _, prefix := range trusted {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// withClientIP stores the resolved client address in the request context.
func withClientIP(trusted []netip.Prefix) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var addr netip.Addr = resolveClientIP(r.RemoteAddr, r.Header.Values("X-Forwarded-For"), trusted)
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), clientIPKey{}, addr)))
		})
	}
}
