package arr

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// maxAppNameLength bounds the server-reported name echoed back in an error.
const maxAppNameLength = 40

type systemStatusResource struct {
	AppName string `json:"appName"`
}

// DetectService checks the service kind before presenting its settings.
func DetectService(ctx context.Context, client *httpclient.Client) (string, error) {
	var resource systemStatusResource
	if err := client.GetJSON(ctx, "/api/v3/system/status", &resource); err != nil {
		return "", err
	}
	app := strings.TrimSpace(resource.AppName)
	switch kind := strings.ToLower(app); kind {
	case "sonarr", "radarr":
		return kind, nil
	case "":
		return "", status.Error(codes.InvalidArgument, "That address answered, but not as Sonarr or Radarr.")
	default:
		return "", status.Error(codes.InvalidArgument, fmt.Sprintf("This is %s, not Sonarr or Radarr.", truncateName(app)))
	}
}

// KindLabel is the display name for a service kind: "Sonarr", "Radarr", or
// the kind itself.
func KindLabel(kind string) string {
	switch kind {
	case "sonarr":
		return "Sonarr"
	case "radarr":
		return "Radarr"
	}
	return kind
}

func truncateName(s string) string {
	if utf8.RuneCountInString(s) <= maxAppNameLength {
		return s
	}
	return string([]rune(s)[:maxAppNameLength]) + "…"
}
