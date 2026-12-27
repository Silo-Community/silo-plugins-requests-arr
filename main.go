// Command silo-plugins-requests-arr handles Silo's movie and series requests
// with Sonarr and Radarr. An administrator chooses whether it runs requests by
// itself (request_system.v1) or only fulfills the ones Silo's built-in system
// approved (request_router.v1).
package main

import (
	_ "embed"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/requests"
	"github.com/Silo-Community/silo-plugins-requests-arr/internal/router"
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
	runtime.ServeManifestWithOptions(manifestJSON, version, runtime.CapabilityServers{RequestRouter: router.New()},
		runtime.WithRequestSystem(system), runtime.WithRequestRules(system), runtime.WithRequestImport(system),
		runtime.WithConfigure(system.Configure), runtime.WithConfigurationChecks(requests.Checks{}))
}
