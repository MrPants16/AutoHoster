package db

import (
	"strings"
	"testing"
)

func validAccountsParams() AccountsParams {
	return AccountsParams{
		DatabaseName:    "autohoster",
		RuntimeUser:     "autohoster",
		RuntimePassword: "runtime-password-0123",
		MigrateUser:     "autohoster_migrate",
		MigratePassword: "migrate-password-0123",
		ClientHost:      "127.0.0.1",
		RequireTLS:      true,
	}
}

func TestAccountsSQL(t *testing.T) {
	var statements []string
	var err error
	statements, err = AccountsSQL(validAccountsParams())
	if err != nil {
		t.Fatal(err)
	}
	var script string = FormatAccountsSQL(statements, "autohoster")
	for _, want := range []string{
		"CREATE DATABASE IF NOT EXISTS `autohoster` CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci;",
		"CREATE USER IF NOT EXISTS 'autohoster_migrate'@'127.0.0.1' IDENTIFIED BY 'migrate-password-0123' REQUIRE SSL;",
		"ALTER USER 'autohoster'@'127.0.0.1' IDENTIFIED BY 'runtime-password-0123' REQUIRE SSL;",
		"GRANT " + migratePrivileges + " ON `autohoster`.* TO 'autohoster_migrate'@'127.0.0.1' WITH GRANT OPTION;",
		"INSERT INTO `autohoster`.admins",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("missing %q in:\n%s", want, script)
		}
	}
	// The runtime account gets no schema-wide privileges here.
	if strings.Contains(script, "TO 'autohoster'@'127.0.0.1'") {
		t.Errorf("runtime account must not get schema-wide grants:\n%s", script)
	}
}

func TestAccountsSQLRejectsBadInput(t *testing.T) {
	var cases map[string]func(params *AccountsParams) = map[string]func(params *AccountsParams){
		"database name":  func(params *AccountsParams) { params.DatabaseName = "auto`hoster" },
		"same users":     func(params *AccountsParams) { params.MigrateUser = params.RuntimeUser },
		"user name":      func(params *AccountsParams) { params.RuntimeUser = "bad'user" },
		"host":           func(params *AccountsParams) { params.ClientHost = "evil' OR 1" },
		"empty host":     func(params *AccountsParams) { params.ClientHost = "" },
		"short password": func(params *AccountsParams) { params.RuntimePassword = "short" },
		"quote":          func(params *AccountsParams) { params.RuntimePassword = "aaaaaaaaaaaaaaaa'; DROP USER x; --" },
		"backslash":      func(params *AccountsParams) { params.MigratePassword = `aaaaaaaaaaaaaaaa\` },
		"newline":        func(params *AccountsParams) { params.MigratePassword = "aaaaaaaaaaaaaaaa\nb" },
		"non-ASCII":      func(params *AccountsParams) { params.MigratePassword = "aaaaaaaaaaaaaaaaä" },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			var params AccountsParams = validAccountsParams()
			change(&params)
			var err error
			_, err = AccountsSQL(params)
			if err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestAccountsSQLWithoutTLS(t *testing.T) {
	var params AccountsParams = validAccountsParams()
	params.RequireTLS = false
	var statements []string
	var err error
	statements, err = AccountsSQL(params)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(statements, "\n"), "REQUIRE NONE") {
		t.Error("expected REQUIRE NONE")
	}
}

func TestLatestVersion(t *testing.T) {
	var latest int64
	var err error
	latest, err = LatestVersion()
	if err != nil {
		t.Fatal(err)
	}
	if latest < 3 {
		t.Errorf("latest version = %d, want at least 3", latest)
	}
}

func TestRuntimeGrantsHaveNoDuplicates(t *testing.T) {
	var seen map[string]bool = make(map[string]bool)
	for _, table := range RuntimeGrantTables() {
		if seen[table] {
			t.Errorf("%s is listed twice", table)
		}
		seen[table] = true
	}
}
