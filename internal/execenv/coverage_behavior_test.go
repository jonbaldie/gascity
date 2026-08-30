package execenv

import (
	"reflect"
	"strings"
	"testing"
)

func TestIsSensitiveKeyRecognizesConfiguredMarkers(t *testing.T) {
	for _, key := range []string{
		"password",
		"service_token",
		"client-secret-value",
		"private_key_path",
		"private-key-path",
		"api_key",
		"api-key",
		"access_key",
		"access-key",
		"credentials_file",
		"oauth_client",
		"auth_json",
		"auth-json",
		"  custom_token  ",
	} {
		if !IsSensitiveKey(key) {
			t.Errorf("IsSensitiveKey(%q) = false, want true", key)
		}
	}
	for _, key := range []string{"", " ", "PATH", "GC_HOME", "MONITOR", "GC_ROLE"} {
		if IsSensitiveKey(key) {
			t.Errorf("IsSensitiveKey(%q) = true, want false", key)
		}
	}
}

func TestFilterInheritedPreservesMalformedAndNonSensitiveEntries(t *testing.T) {
	input := []string{"NO_EQUALS", "PATH=/bin", "TOKEN=value", "ROLE_VALUE=ok", "=empty"}
	want := []string{"NO_EQUALS", "PATH=/bin", "ROLE_VALUE=ok", "=empty"}
	if got := FilterInherited(input); !reflect.DeepEqual(got, want) {
		t.Fatalf("FilterInherited() = %#v, want %#v", got, want)
	}
}

func TestMergeMapEmptyOverridesReturnsFilteredEnvironment(t *testing.T) {
	input := []string{"PATH=/bin", "API_KEY=ambient"}
	want := []string{"PATH=/bin"}
	if got := MergeMap(input, nil); !reflect.DeepEqual(got, want) {
		t.Fatalf("MergeMap() = %#v, want %#v", got, want)
	}
}

func TestMergeMapSortsAndReplacesOverrides(t *testing.T) {
	got := MergeMap(
		[]string{"Z=old", "A=old", "AB=keep"},
		map[string]string{"Z": "new", "A": "new"},
	)
	want := []string{"AB=keep", "A=new", "Z=new"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("MergeMap() = %#v, want %#v", got, want)
	}
}

func TestMergeEntriesReplacesExactKeysAndAppendsMalformedEntries(t *testing.T) {
	got := MergeEntries(
		[]string{"A=old", "AB=keep", "SECRET=ambient", "NO_EQUALS"},
		[]string{"A=new", "BROKEN"},
	)
	want := []string{"AB=keep", "NO_EQUALS", "A=new", "BROKEN"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("MergeEntries() = %#v, want %#v", got, want)
	}
}

func TestRedactTextHandlesEmptyShortAndOverlappingValues(t *testing.T) {
	if got := RedactText(""); got != "" {
		t.Fatalf("RedactText(\"\") = %q, want empty", got)
	}
	text := "small=abc long=abcdef repeat=abcdef path=/tmp"
	got := RedactText(text, []string{"SHORT_TOKEN=abc", "LONG_TOKEN=abcdef", "DUP_TOKEN=abcdef"})
	if strings.Contains(got, "abcdef") {
		t.Fatalf("RedactText() leaked long value: %q", got)
	}
	if !strings.Contains(got, "small=abc") {
		t.Fatalf("RedactText() redacted a short value: %q", got)
	}
}

func TestRedactTextSortsOverlappingSecretValuesAndSkipsMalformedEntries(t *testing.T) {
	got := RedactText(
		"abcdef NO_EQUALS",
		[]string{"SHORT_TOKEN=cdef", "LONG_TOKEN=abcdef", "NO_EQUALS", "ROLE=ordinary"},
	)
	if got != Redacted+" NO_EQUALS" {
		t.Fatalf("RedactText() = %q, want longest value redacted first", got)
	}
}

func TestRedactTextRedactsFourCharacterSecret(t *testing.T) {
	got := RedactText("value=1234", []string{"FOUR_TOKEN=1234"})
	if got != "value="+Redacted {
		t.Fatalf("RedactText() = %q, want four-character value redacted", got)
	}
}

func TestSensitiveValuesDeduplicatesAndOrdersByLength(t *testing.T) {
	got := sensitiveValues(
		[]string{"SHORT_TOKEN=abcd", "LONG_TOKEN=abcdef", "DUP_TOKEN=abcdef"},
		[]string{"OTHER_TOKEN=abcde"},
	)
	want := []string{"abcdef", "abcde", "abcd"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("sensitiveValues() = %#v, want %#v", got, want)
	}
}

func TestRedactTextRecognizesAssignmentForms(t *testing.T) {
	got := RedactText("--api-key secret123 AUTH_JSON: {value} --password=secret456")
	for _, secret := range []string{"secret123", "{value}", "secret456"} {
		if strings.Contains(got, secret) {
			t.Fatalf("RedactText() leaked %q in %q", secret, got)
		}
	}
	if strings.Count(got, Redacted) != 3 {
		t.Fatalf("RedactText() = %q, want three redactions", got)
	}
}
