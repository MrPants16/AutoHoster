package ratelimit

import (
	"net/netip"
	"testing"
	"time"
)

func testSettings() Settings {
	return Settings{PerSecond: 1, Burst: 3, IdleAfter: time.Minute, MaxKeys: 2}
}

func TestBurstThenRefuse(t *testing.T) {
	var limiter *Limiter = New(testSettings())
	var now time.Time = time.Unix(1000, 0)
	for index := 0; index < 3; index++ {
		var ok bool
		ok, _ = limiter.Allow("a", now)
		if !ok {
			t.Fatalf("request %d of the burst refused", index+1)
		}
	}
	var ok bool
	var wait time.Duration
	ok, wait = limiter.Allow("a", now)
	if ok || wait <= 0 || wait > time.Second {
		t.Errorf("4th request: ok=%v wait=%v, want refused with a wait up to 1 s", ok, wait)
	}
	// A refused request doesn't use up a token: one second later one is back.
	ok, _ = limiter.Allow("a", now.Add(time.Second))
	if !ok {
		t.Error("token not refilled after 1 s")
	}
	// Other keys have their own bucket.
	ok, _ = limiter.Allow("b", now)
	if !ok {
		t.Error("key b limited by key a")
	}
}

func TestMaxKeysFailsClosedAndIdleKeysExpire(t *testing.T) {
	var limiter *Limiter = New(testSettings())
	var now time.Time = time.Unix(1000, 0)
	var ok bool
	ok, _ = limiter.Allow("a", now)
	if !ok {
		t.Fatal("a refused")
	}
	ok, _ = limiter.Allow("b", now)
	if !ok {
		t.Fatal("b refused")
	}
	ok, _ = limiter.Allow("c", now)
	if ok {
		t.Error("third key accepted although MaxKeys is 2")
	}
	ok, _ = limiter.Allow("c", now.Add(2*time.Minute))
	if !ok {
		t.Error("idle keys not forgotten")
	}
	if limiter.Len() != 1 {
		t.Errorf("Len = %d, want 1", limiter.Len())
	}
}

func TestRetryAfterSeconds(t *testing.T) {
	var cases map[time.Duration]int = map[time.Duration]int{
		0:                       1,
		time.Millisecond:        1,
		time.Second:             1,
		1500 * time.Millisecond: 2,
		time.Minute:             60,
	}
	for wait, want := range cases {
		var got int = RetryAfterSeconds(wait)
		if got != want {
			t.Errorf("RetryAfterSeconds(%v) = %d, want %d", wait, got, want)
		}
	}
}

func TestIPKey(t *testing.T) {
	var cases map[string]string = map[string]string{
		"192.0.2.7":                 "192.0.2.7",
		"::ffff:192.0.2.7":          "192.0.2.7",
		"2001:db8:1:2:3:4:5:6":      "2001:db8:1:2::/64",
		"2001:db8:1:2:ffff:ffff::1": "2001:db8:1:2::/64",
	}
	for input, want := range cases {
		var got string = IPKey(netip.MustParseAddr(input))
		if got != want {
			t.Errorf("IPKey(%s) = %s, want %s", input, got, want)
		}
	}
}
