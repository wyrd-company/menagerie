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
	// upstreams is the template with which a directive names a port of its own container.
	upstreams = regexp.MustCompile(`\{\{\s*upstreams(?:\s+https?)?\s+([0-9]+)\s*\}\}`)
)

// address is where a browser reaches the port of a container, from the labels that
// caddy-docker-proxy routes by: the first site with a directive of its own that sends to
// the port. It is nil when no label says so, as with another proxy.
func address(labels map[string]string, port string) *url.URL {
	if port == "" {
		return nil
	}
	for _, label := range slices.Sorted(maps.Keys(labels)) {
		if !site.MatchString(label) || !routes(labels, label, port) {
			continue
		}
		for _, name := range strings.FieldsFunc(labels[label], func(r rune) bool { return r == ',' || r == ' ' }) {
			if u := siteURL(name); u != nil {
				return u
			}
		}
	}
	return nil
}

// routes reports whether a directive directly in the site sends to the port. A nested one
// can serve only some of the site's paths.
func routes(labels map[string]string, site, port string) bool {
	for label, value := range labels {
		directive, ok := strings.CutPrefix(label, site+".")
		if !ok || strings.Contains(directive, ".") {
			continue
		}
		for _, match := range upstreams.FindAllStringSubmatch(value, -1) {
			if match[1] == port {
				return true
			}
		}
	}
	return false
}

// siteURL is a Caddy site address as a URL, https unless it says otherwise, or nil for one
// that names no single host.
func siteURL(name string) *url.URL {
	if !strings.Contains(name, "://") {
		name = "https://" + name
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
