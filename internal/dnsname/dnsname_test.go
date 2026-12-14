package dnsname

import "testing"

func TestValidate(t *testing.T) {
	cases := []struct {
		in string
		ok bool
	}{
		{"a.example.test", true},
		{"A.Example.TEST", true},
		{"localhost", true},
		{"x-1.example.com", true},
		{"", false},
		{"a..example.com", false},
		{".example.com", false},
		{"example.com.", false}, // callers Normalize first
		{"-a.example.com", false},
		{"a-.example.com", false},
		{"a b.example.com", false},
		{"a.example.com\n127.0.0.1 evil.com", false},
		{"a/b.example.com", false},
		{"a_b.example.com", false},
		{"ä.example.com", false},
		{string(make([]byte, 64)) + ".com", false},
	}
	for _, c := range cases {
		err := Validate(c.in)
		if (err == nil) != c.ok {
			t.Errorf("Validate(%q) = %v, want ok=%v", c.in, err, c.ok)
		}
	}
}

func TestNormalize(t *testing.T) {
	if got := Normalize("A.Example.COM."); got != "a.example.com" {
		t.Fatalf("got %q", got)
	}
}
