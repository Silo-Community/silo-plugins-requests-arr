// Package requests is a request system that orders from Radarr and Sonarr by
// itself. Silo stores its records and says who may do what; everything a
// request does and says is decided here.
package requests

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Host is what the plugin needs of Silo's RequestSystemHost.
// *runtimehost.RequestSystemClient implements it.
type Host interface {
	GetRecords(ctx context.Context, ids []string) ([]*pluginv1.RequestRecord, error)
	FindRecordsByTitle(ctx context.Context, title *pluginv1.RequestTitle, openOnly bool) ([]*pluginv1.RequestRecord, error)
	Commit(ctx context.Context, writes []*pluginv1.RequestRecordWrite, actToken string) ([]*pluginv1.RequestRecord, *pluginv1.RequestCommitProblem, error)
	LibraryFacts(ctx context.Context, titles []*pluginv1.RequestTitle) ([]*pluginv1.LibraryTitleFacts, error)
	LibraryFactsFor(ctx context.Context, accountID, profileID string, titles []*pluginv1.RequestTitle) ([]*pluginv1.LibraryTitleFacts, error)
	Notify(ctx context.Context, req *pluginv1.NotifyRequestRequest) error
}

// Server implements request_system.v1 and its rules.
type Server struct {
	pluginv1.UnimplementedRequestSystemServer
	pluginv1.UnimplementedRequestRulesServer
	pluginv1.UnimplementedRequestImportServer
	// host returns nil until Silo has connected.
	host     func() Host
	now      func() time.Time
	settings atomic.Pointer[settings]
	names    names
}

// New returns a server without settings. Configure brings them.
func New(host func() Host) *Server {
	s := &Server{host: host, now: time.Now}
	s.settings.Store(&settings{})
	return s
}

// Configure takes the saved settings when the plugin starts. An entry that
// cannot be read does not stop the plugin: it has to run to be set up again.
func (s *Server) Configure(ctx context.Context, entries []*pluginv1.ConfigEntry) error {
	read, err := readSettings(entries)
	if err != nil {
		logProblem(ctx, slog.LevelError, "some settings could not be read", "error", err)
	}
	s.settings.Store(&read)
	return nil
}

func (s *Server) current() settings { return *s.settings.Load() }

func (s *Server) connected() (Host, error) {
	if host := s.host(); host != nil {
		return host, nil
	}
	return nil, status.Error(codes.Unavailable, "Silo has not connected to the plugin yet")
}

// Describe reports what can be requested with the current settings.
func (s *Server) Describe(context.Context, *pluginv1.DescribeRequestSystemRequest) (*pluginv1.DescribeRequestSystemResponse, error) {
	current := s.current()
	out := &pluginv1.DescribeRequestSystemResponse{Ready: true}
	var with4K []string
	for _, mediaType := range []string{movie, series} {
		if current.takes(mediaType) {
			out.MediaTypes = append(out.MediaTypes, mediaType)
		}
		if current.offers4K(mediaType) {
			with4K = append(with4K, mediaType)
		}
	}
	if len(out.MediaTypes) == 0 {
		out.MediaTypes = []string{movie, series}
		out.Ready, out.Problem = false, "Add a Radarr or Sonarr server in Settings > Requests."
	}
	if len(with4K) > 0 {
		out.Permissions = []*pluginv1.RequestPermission{{
			Key: requestsystem.Permission4K, Name: "Request 4K", Description: "Request the 4K version.",
			MediaTypes: with4K, Suggested: pluginv1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_APPROVAL,
		}}
	}
	return out, nil
}

// errStale reports that the record changed since it was read.
var errStale = errors.New("the request changed in the meantime")

func update(record *pluginv1.RequestRecord) []*pluginv1.RequestRecordWrite {
	return []*pluginv1.RequestRecordWrite{{Write: &pluginv1.RequestRecordWrite_Update{Update: record}}}
}
