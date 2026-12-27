package arr

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"testing"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
)

func TestRedact(t *testing.T) {
	request := func(address string, err error) error {
		return fmt.Errorf("httpclient: request failed: %w", &url.Error{Op: "Post", URL: address, Err: err})
	}
	for _, test := range []struct {
		err  error
		want string
	}{
		{request("http://10.1.2.3:7878/api/v3/movie", errors.New("EOF")), `httpclient: request failed: Post "…": EOF`},
		{request("http://radarr:7878/radarr/api/v3/movie?apikey=k", errors.New("dial tcp 10.1.2.3:7878: connect: connection refused")), `httpclient: request failed: Post "…": dial tcp …: connect: connection refused`},
		{request("http://[fd00::12]:7878/", errors.New("read tcp [fd00::1]:50412->[fd00::12]:7878: i/o timeout")), `httpclient: request failed: Post "…": read tcp …->…: … timeout`},
		{request("http://radarr:7878/", &net.DNSError{Err: "no such host", Name: "radarr", Server: "10.0.0.53:53"}), `httpclient: request failed: Post "…": lookup … on …: no such host`},
		{request("https://radarr.home.example/", x509.HostnameError{Certificate: &x509.Certificate{DNSNames: []string{"proxy.example"}}, Host: "radarr.home.example"}), `httpclient: request failed: Post "…": the certificate is for another address`},
		{&httpclient.StatusError{StatusCode: 502, Body: "<html>nginx at proxy</html>", Message: "<html>nginx at proxy</html>"}, "HTTP 502"},
		{&httpclient.StatusError{StatusCode: 500, Body: "{}", Message: "Access to the path '/mnt/My films/Dune (2021)' is denied."}, "HTTP 500: Access to the path '…' is denied."},
	} {
		if got := Redact(test.err); got != test.want {
			t.Errorf("%v:\n got %s\nwant %s", test.err, got, test.want)
		}
	}
	for text, want := range map[string]string{
		"Root folder '/media/films' does not exist":                    "Root folder '…' does not exist",
		`Path "D:\My films\Dune" is already configured`:                `Path "…" is already configured`,
		"Folder /media/films is not writable by user abc":              "Folder … is not writable by user abc",
		`Unable to reach \\nas\films`:                                  "Unable to reach …",
		"Unable to reach nas.home.example or 10.1.2.3":                 "Unable to reach … or …",
		"Key 0123456789abcdef0123456789abcdef is wrong":                "Key … is wrong",
		"Quality Profile does not exist":                               "Quality Profile does not exist",
		"This movie has already been added":                            "This movie has already been added",
		"Der Stammordner “/daten/filme” existiert nicht, bitte prüfen": "Der Stammordner “…” existiert nicht, bitte prüfen",
	} {
		if got := RedactText(text); got != want {
			t.Errorf("%s:\n got %s\nwant %s", text, got, want)
		}
	}
}
