package ports

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
)

func testPolicy() Policy {
	return NewPolicy(map[uint16]string{8080: "AutoHoster dashboard", 9000: "AutoHoster webhooks", 0: "ignored"})
}

func TestParseRange(t *testing.T) {
	var policy Policy = testPolicy()
	var good map[[2]string]Range = map[[2]string]Range{
		{"8100", "8199"}:   {Start: 8100, End: 8199},
		{" 8100 ", "8100"}: {Start: 8100, End: 8100},
		{"1024", "1100"}:   {Start: 1024, End: 1100},
		{"60000", "65535"}: {Start: 60000, End: 65535},
	}
	for input, want := range good {
		var got Range
		var err error
		got, err = policy.ParseRange(input[0], input[1])
		if err != nil || got != want {
			t.Errorf("ParseRange(%q, %q) = %v, %v", input[0], input[1], got, err)
		}
	}
	var bad map[[2]string]string = map[[2]string]string{
		{"", "8199"}:      "start",
		{"1023", "8199"}:  "start",
		{"8100", "65536"}: "end",
		{"08100", "8199"}: "start",
		{"8100", "-1"}:    "end",
		{"8100", "81x"}:   "end",
		{"8200", "8100"}:  "end",
		{"8000", "8100"}:  "end", // includes the dashboard's 8080
		{"3000", "4000"}:  "end", // includes MySQL's 3306
	}
	for input, field := range bad {
		var err error
		_, err = policy.ParseRange(input[0], input[1])
		var problems FieldErrors
		if !errors.As(err, &problems) || problems[field] == "" {
			t.Errorf("ParseRange(%q, %q): %v, want a problem with %s", input[0], input[1], err, field)
		}
	}
	var err error
	_, err = policy.ParseRange("8000", "8100")
	if !strings.Contains(err.Error(), "8080 (AutoHoster dashboard)") {
		t.Errorf("deny-list message: %v", err)
	}
}

func TestPickFree(t *testing.T) {
	var policy Policy = testPolicy()
	var portRange Range = Range{Start: 8078, End: 8082}
	var cases []struct {
		used []uint16
		want uint16
	}
	cases = append(cases,
		struct {
			used []uint16
			want uint16
		}{nil, 8078},
		struct {
			used []uint16
			want uint16
		}{[]uint16{8078, 8079}, 8081}, // 8080 is deny-listed
		struct {
			used []uint16
			want uint16
		}{[]uint16{8079, 9999}, 8078},
	)
	for _, testCase := range cases {
		var got uint16
		var err error
		got, err = policy.PickFree(portRange, testCase.used)
		if err != nil || got != testCase.want {
			t.Errorf("PickFree(used %v) = %d, %v; want %d", testCase.used, got, err, testCase.want)
		}
	}
	var err error
	_, err = policy.PickFree(portRange, []uint16{8078, 8079, 8081, 8082})
	var full *FullError
	if !errors.As(err, &full) || err.Error() != "no free ports in range 8078–8082" {
		t.Errorf("full range: %v", err)
	}
	if free := policy.FreeCount(portRange, []uint16{8078, 9999}); free != 3 {
		t.Errorf("FreeCount = %d, want 3", free)
	}
	// The top of the port space doesn't wrap around.
	var top uint16
	top, err = policy.PickFree(Range{Start: 65535, End: 65535}, nil)
	if err != nil || top != 65535 {
		t.Errorf("top port: %d, %v", top, err)
	}
	_, err = policy.PickFree(Range{Start: 65535, End: 65535}, []uint16{65535})
	if !errors.As(err, &full) {
		t.Errorf("top port full: %v", err)
	}
}

func TestCheckRequested(t *testing.T) {
	var policy Policy = NewPolicy(map[uint16]string{8150: "AutoHoster webhooks"})
	var portRange Range = Range{Start: 8100, End: 8199}
	var used []uint16 = []uint16{8101}
	if err := policy.CheckRequested(portRange, used, 8102); err != nil {
		t.Errorf("free port: %v", err)
	}
	if err := policy.CheckRequested(portRange, used, 8101); !errors.Is(err, ErrPortTaken) {
		t.Errorf("taken port: %v", err)
	}
	var request *RequestError
	if err := policy.CheckRequested(portRange, used, 8200); !errors.As(err, &request) || !strings.Contains(err.Error(), "outside the port range 8100–8199") {
		t.Errorf("outside: %v", err)
	}
	if err := policy.CheckRequested(portRange, used, 8150); !errors.As(err, &request) || !strings.Contains(err.Error(), "reserved") {
		t.Errorf("reserved: %v", err)
	}
}

func TestPortOf(t *testing.T) {
	var cases map[string]uint16 = map[string]uint16{
		"127.0.0.1:8080":          8080,
		"[::1]:9000":              9000,
		":8443":                   8443,
		"localhost:3307":          3307,
		"tcp://127.0.0.1:2375":    2375,
		"tcp://socket-proxy:2375": 2375,
		"":                        0,
		"unix:///run/docker.sock": 0,
		"127.0.0.1":               0,
		"host:99999":              0,
	}
	for address, want := range cases {
		if got := PortOf(address); got != want {
			t.Errorf("PortOf(%q) = %d, want %d", address, got, want)
		}
	}
}

func TestFreeOnHost(t *testing.T) {
	var listener net.Listener
	var err error
	listener, err = net.Listen("tcp", ":0") // #nosec G102 -- must collide with FreeOnHost's all-interface check
	if err != nil {
		t.Skip("can't listen:", err)
	}
	defer func() { _ = listener.Close() }()
	var port uint16 = PortOf(listener.Addr().String())
	if port == 0 {
		t.Fatalf("no port in %s", listener.Addr())
	}
	if FreeOnHost(context.Background(), port) {
		t.Errorf("port %d is in use but reported free", port)
	}
}

func TestDeniedPortsIncludeBase(t *testing.T) {
	var policy Policy = testPolicy()
	for _, port := range []uint16{22, 80, 443, 3306, 2375, 8080, 9000} {
		if _, denied := policy.Denied(port); !denied {
			t.Errorf("port %d not deny-listed", port)
		}
	}
	if _, denied := policy.Denied(0); denied {
		t.Error("port 0 deny-listed")
	}
}
