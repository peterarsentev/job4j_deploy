package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEnvFileTreatsValuesLiterally(t *testing.T) {
	filename := filepath.Join(t.TempDir(), ".env")
	content := "# Comment\n\nexport JOB4J_TEST_ONE='literal $HOME # xyz'\r\n" +
		"JOB4J_TEST_TWO=\"postgresql://user:pass@localhost/db?example=a=b\"\n" +
		"JOB4J_TEST_THREE=$(echo untouched)\n"
	if err := os.WriteFile(filename, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	values, err := readEnvFile(filename)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"JOB4J_TEST_ONE":   "literal $HOME # xyz",
		"JOB4J_TEST_TWO":   "postgresql://user:pass@localhost/db?example=a=b",
		"JOB4J_TEST_THREE": "$(echo untouched)",
	} {
		if got := values[name]; got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}
