package t3code

import (
	"net/url"
	"testing"
)

func TestAddressIsTheSiteThatRoutesToTheServersPort(t *testing.T) {
	for name, tc := range map[string]struct {
		labels map[string]string
		want   string
	}{
		"one of several sites": {map[string]string{
			"caddy_0": "other.example.test", "caddy_0.reverse_proxy": "{{upstreams 80}}",
			"caddy_1": "t3.example.test", "caddy_1.import": "internal_tls", "caddy_1.reverse_proxy": "{{upstreams 3773}}",
		}, "https://t3.example.test"},
		"a site alone":     {map[string]string{"caddy": "t3.example.test", "caddy.reverse_proxy": "{{ upstreams http 3773 }}"}, "https://t3.example.test"},
		"an ordered proxy": {map[string]string{"caddy": "t3.example.test", "caddy.1_reverse_proxy": "{{upstreams 3773}}"}, "https://t3.example.test"},
		"the http port":    {map[string]string{"caddy": "t3.example.test:80", "caddy.reverse_proxy": "{{upstreams 3773}}"}, "http://t3.example.test:80"},
		"a path of the site": {map[string]string{
			"caddy": "example.test", "caddy.0_reverse_proxy": "/api* {{upstreams 3773}}", "caddy.1_reverse_proxy": "{{upstreams 8080}}",
		}, ""},
		"a competing path": {map[string]string{
			"caddy": "example.test", "caddy.0_reverse_proxy": "/pair* {{upstreams 8080}}", "caddy.1_reverse_proxy": "{{upstreams 3773}}",
		}, ""},
		"a competing handler": {map[string]string{
			"caddy": "example.test", "caddy.handle": "/pair*", "caddy.handle.reverse_proxy": "{{upstreams 8080}}", "caddy.reverse_proxy": "{{upstreams 3773}}",
		}, ""},
		"a second upstream":            {map[string]string{"caddy": "example.test", "caddy.reverse_proxy": "{{upstreams 3773}}", "caddy.reverse_proxy.to": "{{upstreams 8080}}"}, ""},
		"another path at the upstream": {map[string]string{"caddy": "example.test", "caddy.reverse_proxy": "{{upstreams 3773}}", "caddy.reverse_proxy.rewrite": "/other"}, ""},
		"a redirect":                   {map[string]string{"caddy": "example.test", "caddy.redir": "/pair https://other.example.test", "caddy.reverse_proxy": "{{upstreams 3773}}"}, ""},
		"a site for a path of the host": {map[string]string{
			"caddy_0": "example.test", "caddy_0.reverse_proxy": "{{upstreams 3773}}", "caddy_1": "example.test/pair*", "caddy_1.reverse_proxy": "{{upstreams 8080}}",
		}, ""},
		"a site for a path of the host in capitals": {map[string]string{
			"caddy_0": "example.test", "caddy_0.reverse_proxy": "{{upstreams 3773}}", "caddy_1": "EXAMPLE.test/pair*", "caddy_1.reverse_proxy": "{{upstreams 8080}}",
		}, ""},
		"a site whose host is a variable": {map[string]string{
			"caddy_0": "example.test", "caddy_0.reverse_proxy": "{{upstreams 3773}}", "caddy_1": "{$APP_HOST}/pair*", "caddy_1.reverse_proxy": "{{upstreams 8080}}",
		}, ""},
		"a template":                  {map[string]string{"caddy": "{{ if true }}example.test{{ end }}", "caddy.reverse_proxy": "{{upstreams 3773}}"}, ""},
		"a snippet":                   {map[string]string{"caddy": "(t3-proxy)", "caddy.reverse_proxy": "{{upstreams 3773}}"}, ""},
		"beside a wildcard":           {map[string]string{"caddy_0": "t3.example.test", "caddy_0.reverse_proxy": "{{upstreams 3773}}", "caddy_2": "*.example.test", "caddy_2.reverse_proxy": "{{upstreams 80}}", "caddy_2.tls.on_demand": ""}, "https://t3.example.test"},
		"beside a path of a wildcard": {map[string]string{"caddy_0": "t3.example.test", "caddy_0.reverse_proxy": "{{upstreams 3773}}", "caddy_1": "*.example.test/pair*", "caddy_1.reverse_proxy": "{{upstreams 80}}"}, ""},
		"the root path alone":         {map[string]string{"caddy_0": "t3.example.test/", "caddy_0.reverse_proxy": "{{upstreams 3773}}", "caddy_1": "*.example.test", "caddy_1.reverse_proxy": "{{upstreams 80}}"}, ""},
		"options and settings": {map[string]string{
			"caddy": "t3.example.test", "caddy.import": "internal_tls", "caddy.tls": "internal", "caddy.encode": "zstd gzip", "caddy.reverse_proxy": "{{upstreams 3773}}", "caddy.reverse_proxy.flush_interval": "-1", "caddy.reverse_proxy.transport.read_buffer": "8k",
		}, "https://t3.example.test"},
		"a named matcher":       {map[string]string{"caddy": "example.test", "caddy.reverse_proxy": "@t3 {{upstreams 3773}}"}, ""},
		"an unknown snippet":    {map[string]string{"caddy": "example.test", "caddy.import": "sample {{upstreams 3773}}"}, ""},
		"http and a port":       {map[string]string{"caddy": "http://t3.example.test:8080", "caddy.reverse_proxy": "{{upstreams 3773}}"}, "http://t3.example.test:8080"},
		"a wildcard and a name": {map[string]string{"caddy": "*.example.test, t3.example.test", "caddy.reverse_proxy": "{{upstreams 3773}}"}, "https://t3.example.test"},
		"only a wildcard":       {map[string]string{"caddy": "*.example.test", "caddy.reverse_proxy": "{{upstreams 3773}}"}, ""},
		"only a port":           {map[string]string{"caddy": ":443", "caddy.reverse_proxy": "{{upstreams 3773}}"}, ""},
		"another port":          {map[string]string{"caddy": "t3.example.test", "caddy.reverse_proxy": "{{upstreams 37730}}"}, ""},
		"only some paths":       {map[string]string{"caddy": "example.test", "caddy.handle_path": "/t3/*", "caddy.handle_path.reverse_proxy": "{{upstreams 3773}}"}, ""},
		"another proxy":         {map[string]string{"traefik.http.routers.t3.rule": "Host(`t3.example.test`)"}, ""},
		"no labels":             {nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			got := ""
			if u := address(tc.labels, "3773"); u != nil {
				got = u.String()
			}
			if got != tc.want {
				t.Errorf("address = %q, want %q", got, tc.want)
			}
		})
	}
	if u := address(map[string]string{"caddy": "t3.example.test", "caddy.reverse_proxy": "{{upstreams}}"}, ""); u != nil {
		t.Errorf("a server without a port has the address %s", u)
	}
}

func TestPairingURLIsT3CodesPairingLink(t *testing.T) {
	if got := pairingURL(url.URL{Scheme: "https", Host: "t3.example.test"}, "SAMPLE+TOKEN"); got != "https://t3.example.test/pair#token=SAMPLE%2BTOKEN" {
		t.Errorf("pairing URL %q", got)
	}
}
