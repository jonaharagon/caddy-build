package main

import (
	"crypto/tls"

	"github.com/caddyserver/caddy/v2/modules/caddytls"
)

// Same effect as caddyserver/caddy#8497 which hopefully comes out soon
func init() {
	caddytls.SupportedCurves["secp256r1mlkem768"] = tls.SecP256r1MLKEM768
	caddytls.SupportedCurves["secp384r1mlkem1024"] = tls.SecP384r1MLKEM1024
}
