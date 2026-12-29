package hb

import "testing"

func TestTokenRoundTrip(t *testing.T) {
	in := Registration{URL: "https://wd.example.com/", MachineID: "hetzner-01", Secret: "0123456789abcdefXYZ", IntervalS: 14400}
	tok, err := EncodeToken(in)
	if err != nil {
		t.Fatal(err)
	}
	if !IsToken(tok) || !IsToken("  "+tok+"\n") {
		t.Fatal("IsToken false")
	}
	out, err := DecodeToken("  " + tok + "\n")
	if err != nil {
		t.Fatal(err)
	}
	in.URL = "https://wd.example.com"
	if out != in {
		t.Fatalf("got %+v want %+v", out, in)
	}
	for _, bad := range []string{"", "https://wd", "swd1_!!!", "swd1_e30", tok[:len(tok)-6]} {
		if _, err := DecodeToken(bad); err == nil {
			t.Errorf("DecodeToken(%q) accepted", bad)
		}
	}
	for _, r := range []Registration{
		{URL: "ftp://x", MachineID: "a", Secret: "0123456789abcdefg"},
		{URL: "https://x", MachineID: "bad id", Secret: "0123456789abcdefg"},
		{URL: "https://x", MachineID: "a", Secret: "short"},
	} {
		if _, err := EncodeToken(r); err == nil {
			t.Errorf("EncodeToken(%+v) accepted", r)
		}
	}
}

func TestTokenVectors(t *testing.T) {
	for _, c := range load(t).Tokens {
		want := Registration{URL: c.URL, MachineID: c.ID, Secret: c.Secret, IntervalS: c.IntervalS}
		if tok, err := EncodeToken(want); err != nil || tok != c.Token {
			t.Errorf("EncodeToken(%s) = %s, %v", c.ID, tok, err)
		}
		if got, err := DecodeToken(c.Token); err != nil || got != want {
			t.Errorf("DecodeToken(%s) = %+v, %v", c.ID, got, err)
		}
	}
}
