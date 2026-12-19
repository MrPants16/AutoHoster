package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestSecretNeverPrintsValue(t *testing.T) {
	var value string = "hunter2-very-secret"
	var secret Secret = NewSecret([]byte(value))
	var holder struct {
		Password Secret
	}
	holder.Password = secret

	var outputs []string = []string{
		secret.String(),
		fmt.Sprint(secret),
		fmt.Sprintf("%v %+v %#v %s %q %x %X %d", secret, secret, secret, secret, secret, secret, secret, secret),
		fmt.Sprintf("%v %+v %#v", holder, holder, holder),
	}

	var jsonBytes []byte
	var err error
	jsonBytes, err = json.Marshal(holder)
	if err != nil {
		t.Fatal(err)
	}
	outputs = append(outputs, string(jsonBytes))

	var logBuffer bytes.Buffer
	var logger *slog.Logger = slog.New(slog.NewTextHandler(&logBuffer, nil))
	logger.Info("test", slog.Any("password", secret), slog.Any("holder", holder))
	var jsonLogBuffer bytes.Buffer
	var jsonLogger *slog.Logger = slog.New(slog.NewJSONHandler(&jsonLogBuffer, nil))
	jsonLogger.Info("test", slog.Any("password", secret))
	outputs = append(outputs, logBuffer.String(), jsonLogBuffer.String())

	var hexValue string = fmt.Sprintf("%x", []byte(value))
	for _, output := range outputs {
		if strings.Contains(output, value) || strings.Contains(output, hexValue) {
			t.Errorf("secret leaked in %q", output)
		}
	}
	if !bytes.Equal(secret.Reveal(), []byte(value)) {
		t.Error("Reveal should return the value")
	}
}

func TestSecretIsSet(t *testing.T) {
	if (Secret{}).IsSet() {
		t.Error("empty secret should not be set")
	}
	if !NewSecret([]byte("x")).IsSet() {
		t.Error("secret with a value should be set")
	}
	if (Secret{}).String() == redactedText {
		t.Error("empty secret should say it is not set")
	}
}
