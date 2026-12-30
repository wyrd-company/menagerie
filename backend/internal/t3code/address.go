// ---
// relationships:
//   implements: workspace-api
//   references: [menagerie, t3-code-pairing-token]
// ---

package t3code

import (
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

var (
	// site is a caddy-docker-proxy label that names a site: "caddy", or "caddy_0" when a
	// container has several.
	site = regexp.MustCompile(`^caddy(_[0-9]+)?$`)
	// literal is a site address that says by itself which host it is for, a wildcard included.
	// A template, a variable, a snippet's name or a port alone does not.
	literal = regexp.MustCompile(`^(?:(https?)://)?((?:\*\.)?[a-z0-9-]+(?:\.[a-z0-9-]+)*)(:[0-9]+)?(/\S*)?$`)
	// order is what numbers a directive's name, to order several or tell them apart.
	order = regexp.MustCompile(`^[0-9]+_|_[0-9]+$`)
	// upstream is a reverse proxy of every path to a port of its own container. A matcher
	// before the template would limit it to some of them.
	upstream = regexp.MustCompile(`^\s*\{\{\s*upstreams(?:\s+https?)?\s+([0-9]+)\s*\}\}\s*$`)
)

// routeless are the directives beside the proxy that send no request elsewhere. What an
// imported snippet does cannot be read here; one that gets no upstream is taken to configure
// the site, as for TLS.
var routeless = []string{"encode", "header", "import", "log", "tls"}

// proxying are the options of the proxy that leave its upstream and the path alone.
var proxying = []string{"flush_interval", "header_down", "header_up", "transport"}

// address is where a browser reaches the port of a container, from the labels that
// caddy-docker-proxy routes by: the first site that has no route but one, of every path to
// the port. It is nil when no label says so, as with another proxy. The address carries a
// token, so there is none when a request for it could reach another app of the container: when
// the site has another route, when another site has its host, and when any site's address
// does not say which host it is for.
func address(labels map[string]string, port string) *url.URL {
	if port == "" {
		return nil
	}
	sites := map[string]int{}
	var found []*url.URL
	for _, label := range slices.Sorted(maps.Keys(labels)) {
		if !site.MatchString(label) {
			continue
		}
		own := map[string]bool{}
		for _, name := range strings.FieldsFunc(strings.ToLower(labels[label]), func(r rune) bool { return r == ',' || r == ' ' }) {
			parts := literal.FindStringSubmatch(name)
			if parts == nil {
				return nil
			}
			scheme, host, at, path := parts[1], parts[2], parts[3], strings.Trim(parts[4], "/")
			wildcard := strings.HasPrefix(host, "*")
			if wildcard && path != "" {
				return nil
			}
			own[host] = true
			if wildcard || path != "" || !routes(labels, label, port) {
				continue
			}
			// As in Caddy, an address without a scheme is https unless its port is 80.
			if scheme == "" {
				scheme = "https"
				if at == ":80" {
					scheme = "http"
				}
			}
			found = append(found, &url.URL{Scheme: scheme, Host: host + at})
		}
		for host := range own {
			sites[host]++
		}
	}
	for _, u := range found {
		if sites[u.Hostname()] == 1 {
			return u
		}
	}
	return nil
}

// routes reports whether a site's one route sends every path to the port.
func routes(labels map[string]string, site, port string) bool {
	proxied := 0
	for label, value := range labels {
		name, ok := strings.CutPrefix(label, site+".")
		if !ok {
			continue
		}
		name, option, _ := strings.Cut(name, ".")
		option, _, _ = strings.Cut(option, ".")
		switch name = order.ReplaceAllString(name, ""); {
		case name == "reverse_proxy" && option != "":
			if !slices.Contains(proxying, order.ReplaceAllString(option, "")) {
				return false
			}
		case name == "reverse_proxy":
			if match := upstream.FindStringSubmatch(value); match == nil || match[1] != port {
				return false
			}
			proxied++
		case !slices.Contains(routeless, name) || strings.Contains(value, "upstreams"):
			return false
		}
	}
	return proxied == 1
}

// pairingURL is the address with T3 Code's pairing page and the token, as the t3 command
// prints it for a base URL. A fragment is not sent to a server.
func pairingURL(address url.URL, token string) string {
	address.Path = "/pair"
	return address.String() + "#" + url.Values{"token": {token}}.Encode()
}
