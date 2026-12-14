package config

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func f404WriteConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARTEX_CONFIG", path)
	return path
}

func TestF404DefaultModeFromConfigFile(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"absent", `{}`, ""},
		{"empty", `{"default_task_mode":""}`, ""},
		{"whitespace", `{"default_task_mode":"   \t "}`, ""},
		{"general_exact", `{"default_task_mode":"general"}`, "general"},
		{"general_mixed_case_and_spaces", `{"default_task_mode":"  GeNeRaL \n"}`, "general"},
		{"security_exact", `{"default_task_mode":"security"}`, "security"},
		{"security_uppercase", `{"default_task_mode":"SECURITY"}`, "security"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f404WriteConfig(t, tc.body)
			t.Setenv(defaultTaskModeEnv, "")

			if got := Load().DefaultTaskMode; got != tc.want {
				t.Errorf("Load().DefaultTaskMode = %q, want %q", got, tc.want)
			}
			if got := DefaultTaskMode(); got != tc.want {
				t.Errorf("DefaultTaskMode() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestF404DefaultModeEnvPrecedence(t *testing.T) {
	t.Run("env_overrides_file_security_to_general", func(t *testing.T) {
		f404WriteConfig(t, `{"default_task_mode":"security"}`)
		t.Setenv(defaultTaskModeEnv, "  GENERAL ")
		if got := Load().DefaultTaskMode; got != "general" {
			t.Fatalf("Load().DefaultTaskMode = %q, want general", got)
		}
	})

	t.Run("env_overrides_file_general_to_security", func(t *testing.T) {
		f404WriteConfig(t, `{"default_task_mode":"general"}`)
		t.Setenv(defaultTaskModeEnv, "Security")
		if got := Load().DefaultTaskMode; got != "security" {
			t.Fatalf("Load().DefaultTaskMode = %q, want security", got)
		}
	})

	t.Run("blank_env_defers_to_config_file", func(t *testing.T) {
		f404WriteConfig(t, `{"default_task_mode":"general"}`)
		t.Setenv(defaultTaskModeEnv, "   ")
		if got := Load().DefaultTaskMode; got != "general" {
			t.Fatalf("Load().DefaultTaskMode = %q, want general", got)
		}
	})

	t.Run("env_works_without_config_file", func(t *testing.T) {
		t.Setenv("ARTEX_CONFIG", filepath.Join(t.TempDir(), "missing.json"))
		t.Setenv(defaultTaskModeEnv, "general")
		if got := Load().DefaultTaskMode; got != "general" {
			t.Fatalf("Load().DefaultTaskMode = %q, want general (Docker env-only deployment)", got)
		}
	})

	t.Run("missing_file_and_unset_env_is_empty", func(t *testing.T) {
		t.Setenv("ARTEX_CONFIG", filepath.Join(t.TempDir(), "missing.json"))
		t.Setenv(defaultTaskModeEnv, "")
		if got := Load().DefaultTaskMode; got != "" {
			t.Fatalf("Load().DefaultTaskMode = %q, want empty", got)
		}
	})
}

func TestF404DefaultModeInvalidIgnoredAndLoggedOnce(t *testing.T) {
	var buf bytes.Buffer
	prev := log.Writer()
	prevFlags := log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(prev)
		log.SetFlags(prevFlags)
	})

	t.Run("invalid_file_value_ignored_and_logged_once", func(t *testing.T) {
		buf.Reset()
		f404WriteConfig(t, `{"default_task_mode":"invalid_file_mode_f404"}`)
		t.Setenv(defaultTaskModeEnv, "")

		for i := 0; i < 3; i++ {
			if got := Load().DefaultTaskMode; got != "" {
				t.Fatalf("call %d: Load().DefaultTaskMode = %q, want empty", i, got)
			}
		}
		out := buf.String()
		if n := strings.Count(out, "invalid_file_mode_f404"); n != 1 {
			t.Fatalf("expected invalid file mode to be logged once, got %d in %q", n, out)
		}
	})

	t.Run("invalid_env_ignored_preserves_valid_file_value", func(t *testing.T) {
		buf.Reset()
		f404WriteConfig(t, `{"default_task_mode":"general"}`)
		t.Setenv(defaultTaskModeEnv, "invalid_env_mode_f404")

		for i := 0; i < 3; i++ {
			if got := Load().DefaultTaskMode; got != "general" {
				t.Fatalf("call %d: Load().DefaultTaskMode = %q, want general", i, got)
			}
		}
		out := buf.String()
		if n := strings.Count(out, "invalid_env_mode_f404"); n != 1 {
			t.Fatalf("expected invalid env mode to be logged once, got %d in %q", n, out)
		}
	})

	t.Run("valid_env_overrides_invalid_file_value", func(t *testing.T) {
		f404WriteConfig(t, `{"default_task_mode":"bad_file_mode_f404_2"}`)
		t.Setenv(defaultTaskModeEnv, "general")
		if got := Load().DefaultTaskMode; got != "general" {
			t.Fatalf("Load().DefaultTaskMode = %q, want general", got)
		}
	})
}

func TestF404ConfigExampleJSONHasDefaultTaskMode(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "config.example.json"))
	if err != nil {
		t.Fatalf("read config.example.json: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatalf("config.example.json is not valid JSON: %v", err)
	}
	if _, ok := raw["default_task_mode"]; !ok {
		t.Fatal("config.example.json missing default_task_mode key")
	}
	var cfg Config
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatalf("unmarshal config.example.json into Config: %v", err)
	}
	if _, ok := normalizeDefaultTaskMode(cfg.DefaultTaskMode); !ok {
		t.Fatalf("config.example.json default_task_mode=%q is not a valid default mode", cfg.DefaultTaskMode)
	}
}
