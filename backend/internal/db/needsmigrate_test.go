package db

import (
	"errors"
	"fmt"
	"testing"

	"github.com/go-sql-driver/mysql"
)

func TestNeedsMigrate(t *testing.T) {
	if !NeedsMigrate(fmt.Errorf("check: %w", ErrSchemaOutdated)) {
		t.Error("outdated schema not recognized")
	}
	if !NeedsMigrate(fmt.Errorf("connect: %w", &mysql.MySQLError{Number: 1044, Message: "Access denied"})) {
		t.Error("missing grants not recognized")
	}
	if NeedsMigrate(&mysql.MySQLError{Number: 1045, Message: "wrong password"}) || NeedsMigrate(errors.New("timeout")) {
		t.Error("other errors must not ask for migrate")
	}
}
