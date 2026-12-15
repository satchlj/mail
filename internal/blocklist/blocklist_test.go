package blocklist

import (
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
)

func TestNormalizeExpandsShorthandAndRejectsMatchEverything(t *testing.T) {
	cases := map[string]string{
		"Bob@X.com":      "bob@x.com",
		"  bob@x.com\t":  "bob@x.com",
		"@x.com":         "*@x.com",
		"x.com":          "*@x.com",
		"*.x.com":        "*@*.x.com",
		"*@*.x.com":      "*@*.x.com",
		"news*@x.com":    "news*@x.com",
		"*@x.com":        "*@x.com",
		"**@x.com":       "*@x.com",
		"bob+tag@x.co.u": "bob+tag@x.co.u",
	}
	for input, want := range cases {
		if got, err := Normalize(input); err != nil || got != want {
			t.Errorf("Normalize(%q) = %q, %v; want %q", input, got, err, want)
		}
	}
	for _, input := range []string{"", "   ", "*", "*@*", "**@**", "*@*.*", "@", ".", "bob @x.com", "a@b@c", "news*", "bob@", "x.*"} {
		if got, err := Normalize(input); err == nil {
			t.Errorf("Normalize(%q) = %q, want an error", input, got)
		}
	}
}

func TestMatchIsAWholeAddressGlob(t *testing.T) {
	cases := []struct {
		pattern, address string
		want             bool
	}{
		{"bob@x.com", "bob@x.com", true},
		{"bob@x.com", "bob@x.com.evil", false},
		{"*@x.com", "anyone@x.com", true},
		// The domain form is the domain only; subdomains need *@*.x.com.
		{"*@x.com", "bob@mail.x.com", false},
		{"*@x.com", "bob@notx.com", false},
		{"*@*.x.com", "bob@mail.x.com", true},
		{"*@*.x.com", "bob@a.b.x.com", true},
		{"*@*.x.com", "bob@x.com", false},
		{"news*@x.com", "news@x.com", true},
		{"news*@x.com", "newsletter@x.com", true},
		{"news*@x.com", "thenews@x.com", false},
		{"*a*a*", "banana", true},
		{"*a*a*", "bnn", false},
		{"a*b*c", "abxbc", true},
	}
	for _, tc := range cases {
		if got := Match(tc.pattern, tc.address); got != tc.want {
			t.Errorf("Match(%q, %q) = %v", tc.pattern, tc.address, got)
		}
	}
	if MatchAny([]string{"*@x.com"}, "") {
		t.Error("an empty address matched")
	}
}

func TestAddressExtractsTheBareLowercasedAddrSpec(t *testing.T) {
	cases := map[string]string{
		"Bob <Bob@X.com>":                     "bob@x.com",
		"bob@x.com":                           "bob@x.com",
		`"Shop, Inc." <deals@shop.example>`:   "deals@shop.example",
		"=?utf-8?q?Caf=C3=A9?= <a@cafe.test>": "a@cafe.test",
		// Spam that net/mail rejects still yields its bracketed address.
		"Win $$$ [today!] <prize@spam.test>": "prize@spam.test",
		"no address here":                    "",
		"":                                   "",
	}
	for input, want := range cases {
		if got := Address(input); got != want {
			t.Errorf("Address(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestPrefilterSearchesOnlyWholeWords(t *testing.T) {
	cases := []struct {
		patterns []string
		want     string
	}{
		{[]string{"bob@x.com"}, `(from:"bob@x.com")`},
		{[]string{"*@x.com", "*@*.x.com"}, `(from:"x.com" or from:"x.com")`},
		// "news*" may be "newsletter", so only the domain is a whole word.
		{[]string{"news*@x.com"}, `(from:"x.com")`},
		// The "*" cuts into "shop", leaving only "example".
		{[]string{"*@*shop.example"}, `(from:"example")`},
		// No literal at all means no prefilter, not a wrong one.
		{[]string{"*@x.com", "a*@*"}, ""},
	}
	for _, tc := range cases {
		if got := Prefilter(tc.patterns); got != tc.want {
			t.Errorf("Prefilter(%q) = %q, want %q", tc.patterns, got, tc.want)
		}
	}
}

func TestSendersWalksNotmuchShowNesting(t *testing.T) {
	raw := []byte(`[[[{"id":"a","headers":{"From":"A <a@x.com>"}},[[{"id":"b","headers":{"From":"b@y.com"}},[]]]]],[[null,[[{"id":"c","headers":{}},[]]]]]]`)
	got, err := Senders(raw)
	if err != nil {
		t.Fatal(err)
	}
	want := []Sender{{"a", "A <a@x.com>"}, {"b", "b@y.com"}, {"c", ""}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("senders = %#v", got)
	}
}

func TestScreenerStateSkipIsBoundedAndRefreshesOrder(t *testing.T) {
	var state ScreenerState
	state.Skip("a", "b", "c")
	state.Skip("a", "d", "d")
	if want := []string{"b", "c", "a", "d"}; !reflect.DeepEqual(state.Skipped, want) {
		t.Fatalf("skipped = %q", state.Skipped)
	}
	many := make([]string, MaxSkipped+5)
	for i := range many {
		many[i] = fmt.Sprintf("id-%d", i)
	}
	state.Skip(many...)
	if len(state.Skipped) != MaxSkipped || state.Skipped[0] != "id-5" {
		t.Fatalf("bounded skip list starts %q (len %d)", state.Skipped[0], len(state.Skipped))
	}

	path := filepath.Join(t.TempDir(), "screener.json")
	if loaded := LoadScreenerState(path); loaded.UUID != "" || loaded.Revisions == nil || len(loaded.Skipped) != 0 {
		t.Fatalf("missing file loaded as %#v", loaded)
	}
	if err := SkipMessages(path, []string{"x", "y"}); err != nil {
		t.Fatal(err)
	}
	if err := SkipMessages(path, []string{"z"}); err != nil {
		t.Fatal(err)
	}
	if loaded := LoadScreenerState(path); !reflect.DeepEqual(loaded.Skipped, []string{"x", "y", "z"}) {
		t.Fatalf("persisted skip list = %q", loaded.Skipped)
	}
}
