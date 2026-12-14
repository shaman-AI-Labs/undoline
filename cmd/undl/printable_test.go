package main

import "testing"

func TestPrintableEscapesControlCharacters(t *testing.T) {
	for in, want := range map[string]string{
		"plain text, zażółć": "plain text, zażółć",
		"ok\n99 user forged": `ok\n99 user forged`,
		"evil\x1b[31mRED":    `evil\x1b[31mRED`,
	} {
		if got := printable(in); got != want {
			t.Errorf("printable(%q) = %q, want %q", in, got, want)
		}
	}
}
