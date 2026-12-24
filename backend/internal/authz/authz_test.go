package authz

import (
	"context"
	"errors"
	"testing"
)

func TestParseID(t *testing.T) {
	var good map[string]uint64 = map[string]uint64{"1": 1, "42": 42, "18446744073709551615": 18446744073709551615}
	for text, want := range good {
		var got uint64
		var err error
		got, err = ParseID(text)
		if err != nil || got != want {
			t.Errorf("ParseID(%q) = %d, %v", text, got, err)
		}
	}
	for _, text := range []string{"", "0", "007", "-1", "+1", "1e3", "1.0", " 1", "١", "18446744073709551616", "999999999999999999999"} {
		var err error
		_, err = ParseID(text)
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("ParseID(%q) accepted", text)
		}
	}
}

func TestLoadOwnSiteRefusesZeroIDs(t *testing.T) {
	// No database needed: zero ids never reach it.
	var err error
	_, err = LoadOwnSite(context.Background(), nil, 0, 1)
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("owner 0: %v", err)
	}
	_, err = LoadOwnSite(context.Background(), nil, 1, 0)
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("site 0: %v", err)
	}
}
