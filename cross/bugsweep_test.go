package main

import (
	"testing"
	"unicode/utf8"
)

func TestCapitalizeMultibyte(t *testing.T) {
	for in, want := range map[string]string{"": "", "abc": "Abc", "élan": "Élan", "“quoted”": "“quoted”"} {
		got := capitalize(in)
		if got != want || !utf8.ValidString(got) {
			t.Errorf("capitalize(%q) = %q, want %q", in, got, want)
		}
	}
}
