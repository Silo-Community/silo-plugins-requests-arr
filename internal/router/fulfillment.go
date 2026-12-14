package router

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr"
	pb "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
	"google.golang.org/protobuf/types/known/structpb"
)

func offer(in arr.Instance) *pb.FulfillmentVariant {
	if in.Is4K {
		return &pb.FulfillmentVariant{Id: "uhd", Label: "4K", Is_4K: true, IsDefault: true}
	}
	return &pb.FulfillmentVariant{Id: "standard", Label: "Standard", IsDefault: true}
}

func routeFields(kind string) []*pb.AdminFormField {
	fields := []*pb.AdminFormField{}
	selectField := func(key, label string, options ...string) {
		f := &pb.AdminFormField{Key: key, Label: label, Control: pb.AdminFormControl_ADMIN_FORM_CONTROL_SELECT, DynamicOptions: len(options) == 0}
		for _, opt := range options {
			f.Options = append(f.Options, &pb.AdminFormOption{Value: opt, Label: opt})
		}
		fields = append(fields, f)
	}
	selectField("root_folder", "Root folder")
	selectField("quality_profile_id", "Quality profile")
	fields = append(fields, &pb.AdminFormField{Key: "tags", Label: "Tags", Control: pb.AdminFormControl_ADMIN_FORM_CONTROL_MULTI_SELECT, DynamicOptions: true}, &pb.AdminFormField{Key: "search_on_add", Label: "Search on add", Control: pb.AdminFormControl_ADMIN_FORM_CONTROL_SWITCH})
	if kind == "sonarr" {
		selectField("series_type", "Series type", "standard", "anime", "daily")
		selectField("monitor", "Monitor", "all", "future", "recent", "lastSeason", "firstSeason", "pilot")
		selectField("metadata_language", "Metadata language")
		fields = append(fields, &pb.AdminFormField{Key: "season_folder", Label: "Season folder", Control: pb.AdminFormControl_ADMIN_FORM_CONTROL_SWITCH})
	} else {
		selectField("minimum_availability", "Minimum availability", "announced", "inCinemas", "released")
	}
	return fields
}

func (s *Server) DescribeConnection(ctx context.Context, req *pb.DescribeConnectionRequest) (*pb.DescribeConnectionResponse, error) {
	in := instanceFromConnection(req.GetConnection())
	d := &pb.DescribeConnectionResponse{SupportsDelegation: true, Revision: "1"}
	if req.GetProbe() {
		ctx, cancel := context.WithTimeout(ctx, validateDetectTimeout)
		defer cancel()
		kind, label, err := detectService(ctx, in)
		if err != nil {
			d.Diagnostics = []*pb.FulfillmentDiagnostic{{Code: "unreachable", Message: "Could not detect the service.", Retryable: true}}
			return d, nil
		}
		if in.Kind != "" && in.Kind != kind {
			d.Diagnostics = []*pb.FulfillmentDiagnostic{{Code: "wrong_service", Field: "service_kind", Message: "The selected service does not match this connection."}}
			return d, nil
		}
		in.Kind = kind
		d.SuggestedConfig, _ = structpb.NewStruct(map[string]any{"service_kind": kind})
		d.DisplayName = label
	}
	switch in.Kind {
	case "radarr":
		d.MediaTypes = []string{"movie"}
		d.RequiredIds = []string{"tmdb"}
	case "sonarr":
		d.MediaTypes = []string{"series"}
		d.RequiredIds = []string{"tvdb"}
		d.SupportsSeasons = true
	default:
		d.Diagnostics = []*pb.FulfillmentDiagnostic{{Code: "service_kind", Field: "service_kind", Message: "Choose Radarr or Sonarr."}}
		return d, nil
	}
	if d.DisplayName == "" {
		d.DisplayName = arr.KindLabel(in.Kind)
	}
	d.ConnectionTypes = []string{in.Kind}
	d.Variants = []*pb.FulfillmentVariant{offer(in)}
	d.RouteFields = routeFields(in.Kind)
	describeRequestFields(ctx, req, in, d)
	return d, nil
}

func validOption(f *pb.AdminFormField, value any) bool {
	switch f.Control {
	case pb.AdminFormControl_ADMIN_FORM_CONTROL_SWITCH:
		_, ok := value.(bool)
		return ok
	case pb.AdminFormControl_ADMIN_FORM_CONTROL_MULTI_SELECT:
		ids, ok := value.([]any)
		if !ok {
			return false
		}
		for _, v := range ids {
			if !positiveID(v) {
				return false
			}
		}
		return true
	}
	if f.Key == "root_folder" {
		v, ok := value.(string)
		return ok && strings.TrimSpace(v) != ""
	}
	if f.DynamicOptions {
		return positiveID(value)
	}
	return slices.ContainsFunc(f.Options, func(o *pb.AdminFormOption) bool { return o.Value == value })
}

func positiveID(value any) bool {
	n, err := strconv.ParseInt(fmt.Sprint(value), 10, 32)
	return err == nil && n > 0
}

func (*Server) ValidateDestination(ctx context.Context, req *pb.ValidateDestinationRequest) (*pb.ValidateDestinationResponse, error) {
	in := instanceFromConnection(req.GetConnection())
	a := req.GetAction()
	v := &pb.ValidateDestinationResponse{FieldErrors: map[string]string{}}
	if (req.GetMediaType() != "movie" && req.GetMediaType() != "series") || kindForMediaType(arr.MediaType(req.GetMediaType())) != in.Kind || a.GetConnectionId() != "" && a.GetConnectionId() != in.ID {
		v.FieldErrors["connection_id"] = "Choose a matching destination."
		return v, nil
	}
	if a.GetVariantId() != "" && a.GetVariantId() != offer(in).Id {
		v.FieldErrors["variant_id"] = "This instance does not provide that version."
	}
	cfg := req.GetConnection().GetConfig().AsMap()
	overrides := a.GetOverrides().AsMap()
	settings := map[string]any{}
	// Monitoring belongs to the connection; actions cannot override it.
	if monitored, ok := in.Options["monitored"]; ok {
		settings["monitored"] = monitored
	}

	for _, f := range routeFields(in.Kind) {
		if value, ok := overrides[f.Key]; ok {
			if !validOption(f, value) {
				v.FieldErrors[f.Key] = "Choose a valid value."
			} else {
				settings[f.Key] = value
			}
			delete(overrides, f.Key)
		} else if x, ok := cfg[f.Key]; ok {
			settings[f.Key] = x
		}
	}
	for k := range overrides {
		v.FieldErrors[k] = "This setting cannot be overridden."
	}
	applyChoices(ctx, in, a.GetChoices().AsMap(), settings, v)
	if !positiveID(settings["quality_profile_id"]) {
		v.FieldErrors["quality_profile_id"] = "Choose a quality profile."
	}
	if strings.TrimSpace(getString(settings, "root_folder")) == "" {
		v.FieldErrors["root_folder"] = "Choose a root folder."
	}
	if in.Kind == "sonarr" && in.AnimeEnabled && settings["series_type"] != "anime" {
		v.Suggestions, _ = structpb.NewStruct(map[string]any{"series_type": "anime"})
	}
	v.Settings, _ = structpb.NewStruct(settings)
	return v, nil
}

func destination(r arr.Request, a *pb.FulfillmentAction, cs []*pb.RouterConnection) *pb.RouterConnection {
	id := a.GetConnectionId()
	if id == "" {
		var instances []arr.Instance
		for _, c := range cs {
			instances = append(instances, instanceFromConnection(c))
		}
		matches := arr.RouteTargets(r, []arr.RequestedQuality{{ID: a.GetVariantId(), Is4K: a.GetVariantId() == "uhd"}}, instances)
		if len(matches) != 1 {
			return nil
		}
		id = matches[0].Instance.ID
	}
	for _, c := range cs {
		if c.Id == id {
			return c
		}
	}
	return nil
}

// Preserve the standard anime preset while letting an explicit route's
// overrides win. Resolve all settings before Silo freezes the order.
func preset(c *pb.RouterConnection, a *pb.FulfillmentAction, r arr.Request, standard bool) *pb.RouterConnection {
	in := instanceFromConnection(c)
	if !r.IsAnime || !in.AnimeEnabled || !standard && a.GetConnectionId() != "" {
		return c
	}
	resolved := arr.ResolveInstance(arr.PlannedTarget{Instance: in, IsAnime: true})
	cfg := c.Config.AsMap()
	cfg["root_folder"] = resolved.RootFolder
	if resolved.QualityProfileID != nil {
		cfg["quality_profile_id"] = *resolved.QualityProfileID
	}
	tags := make([]any, len(resolved.Tags))
	for i, t := range resolved.Tags {
		tags[i] = t
	}
	cfg["tags"] = tags
	maps.Copy(cfg, resolved.Options)
	st, _ := structpb.NewStruct(cfg)
	return &pb.RouterConnection{Id: c.Id, BaseUrl: c.BaseUrl, ApiKey: c.ApiKey, Config: st}
}

func (s *Server) Plan(ctx context.Context, req *pb.PlanRequest) (*pb.PlanResponse, error) {
	p := &pb.PlanResponse{}
	r := descriptorToRequest(req.GetRequest())
	seen := map[string]bool{}
	for _, a := range req.GetActions() {
		omit := func(code, msg string) {
			p.Omissions = append(p.Omissions, &pb.FulfillmentOmission{ActionId: a.GetId(), Reason: &pb.FulfillmentDiagnostic{Code: code, Message: msg}})
		}
		c := destination(r, a, req.GetConnections())
		if c == nil {
			omit("connection", "Choose a matching destination.")
			continue
		}
		if r.MediaType == arr.MediaTypeSeries && (r.TVDBID == nil || *r.TVDBID <= 0) || r.MediaType == arr.MediaTypeMovie && r.TMDBID <= 0 {
			omit("missing_id", "A required external ID is missing.")
			continue
		}
		if req.GetExactSeasons() && len(r.Seasons) == 0 {
			omit("scope", "Choose valid season numbers.")
			continue
		}
		v, err := s.ValidateDestination(ctx, &pb.ValidateDestinationRequest{MediaType: string(r.MediaType), Connection: preset(c, a, r, req.GetSource() == "standard"), Action: a})
		if err != nil {
			return nil, err
		}
		if len(v.Diagnostics) > 0 {
			p.Omissions = append(p.Omissions, &pb.FulfillmentOmission{ActionId: a.Id, Reason: v.Diagnostics[0]})
			continue
		}
		if len(v.FieldErrors) > 0 {
			for _, msg := range v.FieldErrors {
				omit("destination", msg)
				break
			}
			continue
		}
		endpoint := strings.TrimRight(c.BaseUrl, "/")
		if endpoint == "" {
			endpoint = c.Id
		}
		if seen[endpoint] {
			omit("duplicate", "Choose a different instance for the extra copy.")
			continue
		}
		seen[endpoint] = true
		variant := offer(instanceFromConnection(c))
		p.Jobs = append(p.Jobs, &pb.FulfillmentJob{Key: c.Id, ConnectionId: c.Id, ActionIds: []string{a.Id}, VariantId: variant.Id, Label: variant.Label, Settings: v.Settings})
	}
	return p, nil
}

func operationInstance(cs []*pb.RouterConnection, j *pb.FulfillmentJob, r arr.Request) (arr.Instance, bool) {
	for _, c := range cs {
		if c.Id == "" || c.Id != j.GetConnectionId() {
			continue
		}
		current := instanceFromConnection(c)
		if current.Kind != kindForMediaType(r.MediaType) || offer(current).Id != j.GetVariantId() {
			break
		}
		// Read credentials from the selected connection and settings only from
		// the approved plan. A later preset edit must not change this order.
		in := instanceFromConnection(&pb.RouterConnection{Id: c.Id, BaseUrl: c.BaseUrl, ApiKey: c.ApiKey, Config: j.Settings})
		in.Kind = current.Kind
		in.Is4K = current.Is4K
		if j.Settings.GetFields()["validate_choices"].GetBoolValue() {
			in.RequireProfile = !j.Settings.GetFields()["locked_profile"].GetBoolValue()
			in.RequireFolder = !j.Settings.GetFields()["locked_folder"].GetBoolValue()
		}
		return in, in.QualityProfileID != nil && *in.QualityProfileID > 0 && in.RootFolder != ""
	}
	return arr.Instance{}, false
}

func (*Server) Submit(ctx context.Context, req *pb.SubmitRequest) (*pb.SubmitResponse, error) {
	r := descriptorToRequest(req.GetRequest())
	out := &pb.SubmitResponse{}
	for _, op := range req.GetOperations() {
		result := &pb.FulfillmentResult{TargetId: op.GetTargetId()}
		out.Results = append(out.Results, result)
		in, ok := operationInstance(req.GetConnections(), op.GetJob(), r)
		if !ok || op.GetOperationKey() == "" || op.GetTargetId() == "" || op.GetExternalId() != "" {
			result.Outcome = pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED
			result.Diagnostic = &pb.FulfillmentDiagnostic{Code: "invalid", Message: "Review the selected instance and settings."}
			continue
		}
		if op.Job.Settings.GetFields()["validate_choices"].GetBoolValue() {
			v := &pb.ValidateDestinationResponse{FieldErrors: map[string]string{}}
			applyChoices(ctx, in, map[string]any{"root_folder": in.RootFolder, "quality_profile_id": itoa(*in.QualityProfileID)}, op.Job.Settings.AsMap(), v)
			if len(v.Diagnostics) > 0 {
				result.Outcome = pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_RETRYABLE
				result.Diagnostic = v.Diagnostics[0]
				continue
			}
			if len(v.FieldErrors) > 0 {
				result.Outcome = pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED
				result.Diagnostic = &pb.FulfillmentDiagnostic{Code: "choices", Message: "Review the selected profile and library folder."}
				continue
			}
		}
		response, err := submit(ctx, r, in)
		switch {
		case errors.Is(err, arr.ErrChoiceConflict):
			result.Outcome = pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED
			result.Diagnostic = &pb.FulfillmentDiagnostic{Code: "choices", Message: "The existing title uses a different quality profile or library folder."}
		case errors.Is(err, arr.ErrMonitoringRestore):
			result.Outcome = pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED
			result.Diagnostic = &pb.FulfillmentDiagnostic{Code: "monitoring", Message: "Check episode monitoring in Sonarr before retrying."}
		case errors.Is(err, arr.ErrStillAdding):
			result.Outcome = pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_RETRYABLE
			result.Diagnostic = &pb.FulfillmentDiagnostic{Code: "adding", Message: "Sonarr is still adding the series.", Retryable: true, RetryAfterSeconds: 30}
		case err != nil || response.ExternalID == "":
			result.Outcome = pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_UNCERTAIN
			result.Diagnostic = &pb.FulfillmentDiagnostic{Code: "uncertain", Message: "Could not confirm the order."}
			if se, ok := errors.AsType[*httpclient.StatusError](err); ok && se.StatusCode >= 400 && se.StatusCode < 500 && se.StatusCode != 409 && se.StatusCode != 408 {
				result.Outcome = pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED
				result.Diagnostic = &pb.FulfillmentDiagnostic{Code: "rejected", Message: "The service rejected this order."}
			}
		default:
			result.Outcome = pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_ACCEPTED
			if response.ExternalStatus == arr.EntrySearchUnconfirmed {
				result.Diagnostic = &pb.FulfillmentDiagnostic{Code: "search_unconfirmed", Message: "The entry exists, but the search could not be confirmed."}
			}
			if response.ExternalStatus == arr.EntryReused || response.ExternalStatus == arr.EntrySearchUnconfirmed {
				result.Outcome = pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_ALREADY_PRESENT
			}
			result.ExternalId = response.ExternalID
			result.Status = "queued"
		}
	}
	return out, nil
}

func (*Server) GetStatus(ctx context.Context, req *pb.GetStatusRequest) (*pb.GetStatusResponse, error) {
	out := &pb.GetStatusResponse{}
	for _, op := range req.GetOperations() {
		r := descriptorToRequest(req.GetRequest())
		in, ok := operationInstance(req.GetConnections(), op.GetJob(), r)
		if !ok {
			continue
		}
		r.ExternalID = op.ExternalId
		var err error
		if r.ExternalID == "" {
			r.ExternalID, err = arr.RecoverOrder(ctx, r, in)
			if err != nil || r.ExternalID == "" {
				continue
			}
		}
		var st arr.FulfillmentStatus
		switch r.MediaType {
		case arr.MediaTypeMovie:
			st, err = arr.NewRadarrClient(nil).CheckMovieStatus(ctx, r, in)
		case arr.MediaTypeSeries:
			st, err = arr.NewSonarrClient(nil).CheckSeriesStatus(ctx, r, in)
		default:
			continue
		}
		if err != nil {
			continue
		}
		out.Results = append(out.Results, &pb.FulfillmentResult{TargetId: op.TargetId, ExternalId: r.ExternalID, Status: string(st.Status), Outcome: pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_ACCEPTED, Progress: progressToProto(st.Progress)})
	}
	return out, nil
}
