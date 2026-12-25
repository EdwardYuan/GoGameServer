package service_proxy

import "testing"

func TestServiceTypeFromName(t *testing.T) {
	cases := map[string]string{
		"game_1":  "game",
		"gate_1":  "gate",
		"proxy_0": "proxy",
		"other_1": "",
	}
	for name, want := range cases {
		if got := serviceTypeFromName(name); got != want {
			t.Fatalf("serviceTypeFromName(%q)=%q want %q", name, got, want)
		}
	}
}
