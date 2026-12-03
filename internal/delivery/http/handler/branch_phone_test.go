package handler

import "testing"

func TestCleanOperatorPhone(t *testing.T) {
	ok := map[string]string{
		"":                      "",
		"   ":                   "",
		" +998 90 123-45-67 ":   "+998 90 123-45-67",
		"+998  (71)  200 00 00": "+998 (71) 200 00 00",
		"1050":                  "1050",
	}
	for in, want := range ok {
		got, err := cleanOperatorPhone(in)
		if err != nil || got != want {
			t.Errorf("cleanOperatorPhone(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"call me", "12", "+998 90 <b>1</b>", "+998 90 123 45 67 89 01 23 45 67 89 01"} {
		if _, err := cleanOperatorPhone(in); err == nil {
			t.Errorf("cleanOperatorPhone(%q): want an error", in)
		}
	}
}
