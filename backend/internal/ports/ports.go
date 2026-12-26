// Package ports holds the port range and hands out host ports to sites
// (PLANNING.md §4.4): the lowest free port in the range, never a
// deny-listed one, inside one transaction that locks the settings row, so
// two sites created at the same moment never get the same port.
package ports

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

// Limits of a port range: no privileged ports.
const (
	MinPort uint16 = 1024
	MaxPort uint16 = 65535
)

// basePorts are never given to a site, whatever the settings say.
var basePorts map[uint16]string = map[uint16]string{
	22:   "SSH",
	80:   "HTTP",
	443:  "HTTPS",
	3306: "MySQL",
	2375: "Docker API",
	2376: "Docker API (TLS)",
}

// ErrNoRange means no port range is set yet.
var ErrNoRange error = errors.New("no port range is set yet: an admin sets it on the Settings page")

// ErrPortTaken means the requested port belongs to another site.
var ErrPortTaken error = errors.New("port is already used by another site")

// Range is an inclusive range of host ports.
type Range struct {
	Start uint16
	End   uint16
}

// Size is the number of ports in the range.
func (r Range) Size() int {
	return int(r.End) - int(r.Start) + 1
}

// Contains reports whether the port is inside the range.
func (r Range) Contains(port uint16) bool {
	return port >= r.Start && port <= r.End
}

// String shows the range as "8100–8199".
func (r Range) String() string {
	return strconv.FormatUint(uint64(r.Start), 10) + "–" + strconv.FormatUint(uint64(r.End), 10)
}

// FullError means every port of the range is in use.
type FullError struct {
	Range Range
}

// Error says which range is full.
func (e *FullError) Error() string {
	return "no free ports in range " + e.Range.String()
}

// RequestError explains why a requested port can't be used.
type RequestError struct {
	Port   uint16
	Reason string
}

// Error names the port and the reason.
func (e *RequestError) Error() string {
	return fmt.Sprintf("port %d %s", e.Port, e.Reason)
}

// FieldErrors maps form field names to problems.
type FieldErrors map[string]string

// Error joins the problems for logs.
func (f FieldErrors) Error() string {
	var keys []string
	for key := range f {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	var parts []string
	for _, key := range keys {
		parts = append(parts, key+": "+f[key])
	}
	return strings.Join(parts, "; ")
}

// Policy knows which ports are never given to a site: the base ports plus
// AutoHoster's own (dashboard, webhook listener, MySQL, Docker API).
type Policy struct {
	denied map[uint16]string
}

// NewPolicy builds the deny-list. reserved maps extra ports to a reason.
func NewPolicy(reserved map[uint16]string) Policy {
	var denied map[uint16]string = make(map[uint16]string, len(basePorts)+len(reserved))
	for port, reason := range basePorts {
		denied[port] = reason
	}
	for port, reason := range reserved {
		if port != 0 {
			denied[port] = reason
		}
	}
	return Policy{denied: denied}
}

// Denied returns why a port is deny-listed, if it is.
func (p Policy) Denied(port uint16) (string, bool) {
	var reason string
	var ok bool
	reason, ok = p.denied[port]
	return reason, ok
}

// DeniedPorts lists the deny-listed ports in order.
func (p Policy) DeniedPorts() []uint16 {
	var list []uint16
	for port := range p.denied {
		list = append(list, port)
	}
	slices.Sort(list)
	return list
}

// ParseRange checks the form values of a port range: whole numbers,
// 1024 ≤ start ≤ end ≤ 65535, and no deny-listed port inside.
func (p Policy) ParseRange(startText string, endText string) (Range, error) {
	var problems FieldErrors = FieldErrors{}
	var start uint16
	var end uint16
	var ok bool
	start, ok = parsePort(startText)
	if !ok {
		problems["start"] = fmt.Sprintf("enter a port from %d to %d", MinPort, MaxPort)
	}
	end, ok = parsePort(endText)
	if !ok {
		problems["end"] = fmt.Sprintf("enter a port from %d to %d", MinPort, MaxPort)
	}
	if len(problems) > 0 {
		return Range{}, problems
	}
	if start > end {
		return Range{}, FieldErrors{"end": "the last port must not be lower than the first"}
	}
	var candidate Range = Range{Start: start, End: end}
	for _, port := range p.DeniedPorts() {
		if candidate.Contains(port) {
			return Range{}, FieldErrors{"end": fmt.Sprintf("the range must not include port %d (%s)", port, p.denied[port])}
		}
	}
	return candidate, nil
}

// parsePort reads a port of a range from a form value.
func parsePort(text string) (uint16, bool) {
	var trimmed string = strings.TrimSpace(text)
	if trimmed == "" || len(trimmed) > 5 || (len(trimmed) > 1 && trimmed[0] == '0') {
		return 0, false
	}
	var value uint64
	var err error
	value, err = strconv.ParseUint(trimmed, 10, 16)
	if err != nil || value < uint64(MinPort) {
		return 0, false
	}
	return uint16(value), true // #nosec G115 -- ParseUint with bitSize 16
}

// PickFree returns the lowest port of the range that is neither used nor
// deny-listed.
func (p Policy) PickFree(portRange Range, used []uint16) (uint16, error) {
	var taken map[uint16]bool = make(map[uint16]bool, len(used))
	for _, port := range used {
		taken[port] = true
	}
	for port := int(portRange.Start); port <= int(portRange.End); port++ {
		var candidate uint16 = uint16(port) // #nosec G115 -- bounded by the range's uint16 values
		var denied bool
		_, denied = p.denied[candidate]
		if !taken[candidate] && !denied {
			return candidate, nil
		}
	}
	return 0, &FullError{Range: portRange}
}

// CheckRequested checks a port asked for on the site form against the range,
// the deny-list and the ports in use.
func (p Policy) CheckRequested(portRange Range, used []uint16, port uint16) error {
	if !portRange.Contains(port) {
		return &RequestError{Port: port, Reason: "is outside the port range " + portRange.String()}
	}
	var reason string
	var denied bool
	reason, denied = p.denied[port]
	if denied {
		return &RequestError{Port: port, Reason: "is reserved (" + reason + ")"}
	}
	if slices.Contains(used, port) {
		return ErrPortTaken
	}
	return nil
}

// FreeCount counts the ports of the range a new site could still get.
func (p Policy) FreeCount(portRange Range, used []uint16) int {
	var free int = 0
	var taken map[uint16]bool = make(map[uint16]bool, len(used))
	for _, port := range used {
		taken[port] = true
	}
	for port := int(portRange.Start); port <= int(portRange.End); port++ {
		var candidate uint16 = uint16(port) // #nosec G115 -- bounded by the range's uint16 values
		var denied bool
		_, denied = p.denied[candidate]
		if !taken[candidate] && !denied {
			free++
		}
	}
	return free
}

// PortOf returns the port of a host:port listen address or a tcp://host:port
// URL, or 0 if there is none.
func PortOf(address string) uint16 {
	var trimmed string = strings.TrimPrefix(address, "tcp://")
	if trimmed == "" || strings.Contains(trimmed, "/") {
		return 0
	}
	var addrPort netip.AddrPort
	var err error
	addrPort, err = netip.ParseAddrPort(trimmed)
	if err == nil {
		return addrPort.Port()
	}
	var portText string
	_, portText, err = net.SplitHostPort(trimmed)
	if err != nil {
		return 0
	}
	var value uint64
	value, err = strconv.ParseUint(portText, 10, 16)
	if err != nil {
		return 0
	}
	return uint16(value) // #nosec G115 -- ParseUint with bitSize 16
}

// FreeOnHost reports whether no program on this machine listens on the port
// (PLANNING.md §4.4 rule 5). It is a hint for the site form and the
// executor, not a guarantee: a program can take the port a moment later.
func FreeOnHost(ctx context.Context, port uint16) bool {
	var listener net.Listener
	var err error
	var config net.ListenConfig
	// All interfaces on purpose: a site's container publishes its port on
	// all of them, so a program on any interface blocks it. Closed at once.
	listener, err = config.Listen(ctx, "tcp", ":"+strconv.FormatUint(uint64(port), 10)) // #nosec G102 -- see above
	if err != nil {
		return false
	}
	_ = listener.Close()
	return true
}
