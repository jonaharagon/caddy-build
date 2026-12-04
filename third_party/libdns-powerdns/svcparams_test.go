package powerdns

import (
	"testing"

	"github.com/libdns/libdns"
)

func TestParamsToStringOrder(t *testing.T) {
	params := libdns.SvcParams{
		"ipv6hint": {"2001:db8::1"},
		"ech":      {"AEz+DQBI"},
		"key65280": {"x"},
		"ipv4hint": {"192.0.2.1"},
		"alpn":     {"h3", "h2", "http/1.1"},
		"port":     {"8443"},
	}
	want := `alpn=h3,h2,http/1.1 port=8443 ipv4hint=192.0.2.1 ech="AEz+DQBI" ipv6hint=2001:db8::1 key65280=x`
	for i := 0; i < 50; i++ { // map iteration order is random
		if got := paramsToString(params); got != want {
			t.Fatalf("got  %s\nwant %s", got, want)
		}
	}
}
