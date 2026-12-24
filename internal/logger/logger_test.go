package logger

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoggerWritesAndRotates(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "workhub.log")

	l, err := NewWithMaxSize(logPath, 150)
	if err != nil {
		t.Fatalf("NewWithMaxSize failed: %v", err)
	}
	defer l.Close()

	l.Infof("first message %s", strings.Repeat("A", 80))
	l.Warnf("second message %s", strings.Repeat("B", 80))
	l.Errorf("third message")

	if err := l.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	backupData, err := os.ReadFile(logPath + ".1")
	if err != nil {
		t.Fatalf("expected rotated backup file %s.1: %v", logPath, err)
	}
	activeData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("expected active log file: %v", err)
	}
	if !strings.Contains(string(backupData), "[INFO]") && !strings.Contains(string(backupData), "[WARN]") {
		t.Fatalf("backup missing rotated content: %q", string(backupData))
	}
	if !strings.Contains(string(activeData), "[ERROR] third message") {
		t.Fatalf("active log missing latest entry: %q", string(activeData))
	}
}
