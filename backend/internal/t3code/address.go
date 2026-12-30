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
// token, so a site that could send a path to another app has none.
func address(labels map[string]string, port string) *url.URL {
	if port == "" {
		return nil
	}
	for _, label := range slices.Sorted(maps.Keys(labels)) {
		if !site.MatchString(label) || !routes(labels, label, port) {
			continue
		}
		for _, name := range names(labels[label]) {
			if u := siteURL(name); u != nil && !shared(labels, label, u.Hostname()) {
				return u
			}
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

// shared reports whether another site of the container has the host too, as one for a path.
func shared(labels map[string]string, own, host string) bool {
	for label, value := range labels {
		if label != own && site.MatchString(label) && strings.Contains(value, host) {
			return true
		}
	}
	return false
}

// names are the addresses that a site's label lists.
func names(label string) []string {
	return strings.FieldsFunc(label, func(r rune) bool { return r == ',' || r == ' ' })
}

// siteURL is a Caddy site address as a URL, or nil for one that names no single host. As in
// Caddy, an address without a scheme is https unless its port is 80.
func siteURL(name string) *url.URL {
	if !strings.Contains(name, "://") {
		if strings.HasSuffix(name, ":80") {
			name = "http://" + name
		} else {
			name = "https://" + name
		}
	}
	u, err := url.Parse(name)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || strings.ContainsAny(u.Host, "*{}") || strings.Trim(u.Path, "/") != "" {
		return nil
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host}
}

// pairingURL is the address with T3 Code's pairing page and the token, as the t3 command
// prints it for a base URL. A fragment is not sent to a server.
func pairingURL(address url.URL, token string) string {
	address.Path = "/pair"
	return address.String() + "#" + url.Values{"token": {token}}.Encode()
}
