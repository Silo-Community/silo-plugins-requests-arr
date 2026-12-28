// Command silo-plugins-requests-arr handles Silo's movie and series requests
// with Sonarr and Radarr.
package main

import (
	_ "embed"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/requests"
)

var version string

//go:embed manifest.json
var manifestJSON []byte

func main() {
	system := requests.New(func() requests.Host {
		if host := runtime.Host(); host != nil {
			return host.RequestSystem()
		}
		return nil
	})
	runtime.ServeManifestWithOptions(manifestJSON, version, runtime.CapabilityServers{},
		runtime.WithRequestSystem(system), runtime.WithRequestRules(system), runtime.WithRequestImport(system),
		runtime.WithConfigure(system.Configure), runtime.WithConfigurationChecks(requests.Checks{}))
}
