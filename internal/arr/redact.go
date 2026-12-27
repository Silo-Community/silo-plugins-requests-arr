package arr

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
)

// hidden stands for what was taken out of a text.
const hidden = "…"

// private matches what may not be written down of a service's own words. It
// takes out too much rather than too little.
var private = []struct {
	pattern *regexp.Regexp
	with    string
}{
	{regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s"'“”‘’«»<>]+`), hidden},
	{regexp.MustCompile(`(?i)\b(api_?key|token|password)=[^\s"'&]+`), "$1=" + hidden},
	{regexp.MustCompile(`(?i)\b[0-9a-f]{32}\b`), hidden}, // an API key
	// Folders. One in quotes can have spaces.
	{regexp.MustCompile(`(["'“‘«])[^"'“”‘’«»]*[/\\][^"'“”‘’«»]*(["'”’»])`), "$1" + hidden + "$2"},
	{regexp.MustCompile(`[^\s"'“”‘’«»(),;]*[/\\][^\s"'“”‘’«»(),;]*`), hidden},
	// Addresses without a scheme.
	{regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}(?::\d+)?\b`), hidden},
	{regexp.MustCompile(`\[?(?:[0-9A-Fa-f]{0,4}:){2,7}[0-9A-Fa-f]{0,4}(?:%\w+)?\]?(?::\d+)?`), hidden},
	{regexp.MustCompile(`(?i)\b[a-z0-9][\w.-]*:\d{2,5}\b`), hidden},
	{regexp.MustCompile(`(?i)\b(?:[a-z0-9](?:[a-z0-9-]*[a-z0-9])?\.)+[a-z]{2,}\b`), hidden},
}

// RedactText takes addresses, folder paths and keys out of a text that a
// service wrote.
func RedactText(text string) string {
	for _, p := range private {
		text = p.pattern.ReplaceAllString(text, p.with)
	}
	return text
}

// Redact returns what an error says without addresses, folder paths and keys.
// Nothing else of an error may be logged or stored.
func Redact(err error) string {
	text := err.Error()
	if e, ok := errors.AsType[*httpclient.StatusError](err); ok {
		// Without a message of its own the answer can be anything, such as the
		// page of a proxy.
		said := fmt.Sprintf("HTTP %d", e.StatusCode)
		if e.Message != e.Body {
			said += ": " + e.Message
		}
		text = strings.ReplaceAll(text, e.Error(), said)
	}
	if e, ok := errors.AsType[x509.HostnameError](err); ok {
		text = strings.ReplaceAll(text, e.Error(), "the certificate is for another address")
	}
	// A host name can be a plain word, which only the error itself can tell.
	var hosts []string
	if e, ok := errors.AsType[*url.Error](err); ok {
		if u, parseErr := url.Parse(e.URL); parseErr == nil {
			hosts = append(hosts, u.Hostname())
		}
	}
	if e, ok := errors.AsType[*net.DNSError](err); ok {
		hosts = append(hosts, e.Name)
	}
	text = RedactText(text)
	for _, host := range hosts {
		if host != "" {
			text = regexp.MustCompile(`(?i)\b`+regexp.QuoteMeta(host)+`\b`).ReplaceAllString(text, hidden)
		}
	}
	return text
}
