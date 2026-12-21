package router

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr"
	pb "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/fulfillment"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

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
		fields = append(fields, &pb.AdminFormField{Key: "search_for_cutoff_unmet", Label: "Search for quality upgrades on add", Control: pb.AdminFormControl_ADMIN_FORM_CONTROL_SWITCH})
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
	in := planningInstance(req.GetConnection())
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
	v := offer(in, req.Host != nil)
	if req.Host != nil {
		if fulfillment.CheckEvidence(req.Host, v.Attributes) != nil {
			d.Diagnostics = []*pb.FulfillmentDiagnostic{{Code: "evidence", Message: "This host cannot verify the requested video resolution."}}
			return d, nil
		}
		d.FieldRoles = map[string]string{"quality_profile_id": fulfillment.FieldRoleProfile, "root_folder": fulfillment.FieldRoleFolder}
	}
	if a := req.Action; a != nil && (!matchesAction(req.Host, a, v) ||
		a.ConnectionId != "" && a.ConnectionId != in.ID || req.MediaType != "" && req.MediaType != d.MediaTypes[0]) {
		d.Diagnostics = []*pb.FulfillmentDiagnostic{{Code: "destination", Message: "Review the selected destination and version."}}
		return d, nil
	}
	d.ConnectionTypes = []string{in.Kind}
	d.Variants = []*pb.FulfillmentVariant{v}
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
	in := planningInstance(req.GetConnection())
	a := req.GetAction()
	v := &pb.ValidateDestinationResponse{FieldErrors: map[string]string{}}
	if (req.GetMediaType() != "movie" && req.GetMediaType() != "series") || kindForMediaType(arr.MediaType(req.GetMediaType())) != in.Kind || a.GetConnectionId() != "" && a.GetConnectionId() != in.ID {
		v.FieldErrors["connection_id"] = "Choose a matching destination."
		return v, nil
	}
	if !matchesAction(req.Host, a, offer(in, req.Host != nil)) {
		v.FieldErrors["variant_id"] = "This instance does not provide that version."
		return v, nil
	}
	cfg := connectionConfig(req.GetConnection())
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
		if c.GetId() == id {
			return c
		}
	}
	return nil
}

// Preserve the standard anime preset while letting an explicit route's
// overrides win. Resolve all settings before Silo freezes the order.
func preset(c *pb.RouterConnection, a *pb.FulfillmentAction, r arr.Request, standard, negotiated bool) *pb.RouterConnection {
	in := instanceFromConnection(c)
	if !r.IsAnime || !standard && a.GetConnectionId() != "" {
		return c
	}
	if !in.AnimeEnabled {
		// Standard previously provided Sonarr's numbering rule as a route
		// override. With results.v1 the provider owns that choice.
		if !negotiated || !standard || in.Kind != "sonarr" {
			return c
		}
		in.AnimeRootFolder, in.AnimeQualityProfileID, in.AnimeTags = "", nil, nil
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
	// An optional alias must never displace a required copy on the same service.
	actions := slices.Clone(req.GetActions())
	sort.SliceStable(actions, func(i, j int) bool { return actions[i].GetRequired() && !actions[j].GetRequired() })
	for _, a := range actions {
		omit := func(code, msg string) {
			p.Omissions = append(p.Omissions, &pb.FulfillmentOmission{ActionId: a.GetId(), Reason: &pb.FulfillmentDiagnostic{Code: code, Message: msg}})
		}
		c := destination(r, a, req.GetConnections())
		if c == nil {
			omit("connection", "Choose a matching destination.")
			continue
		}
		if !validTitle(r) {
			omit("missing_id", "A required external ID is missing.")
			continue
		}
		if req.GetExactSeasons() && len(r.Seasons) == 0 {
			omit("scope", "Choose valid season numbers.")
			continue
		}
		v, err := s.ValidateDestination(ctx, &pb.ValidateDestinationRequest{MediaType: string(r.MediaType), Connection: preset(c, a, r, req.GetSource() == "standard", req.Host != nil), Action: a, Host: req.Host})
		if err != nil {
			return nil, err
		}
		if len(v.Diagnostics) > 0 {
			p.Omissions = append(p.Omissions, &pb.FulfillmentOmission{ActionId: a.Id, Reason: v.Diagnostics[0]})
			continue
		}
		if len(v.FieldErrors) > 0 {
			first := slices.Sorted(maps.Keys(v.FieldErrors))[0]
			omit("destination", v.FieldErrors[first])
			continue
		}
		endpoint := destinationAddress(c)
		if seen[endpoint] {
			omit("duplicate", "Choose a different instance for the extra copy.")
			continue
		}
		seen[endpoint] = true
		variant := offer(planningInstance(c), req.Host != nil)
		job := fulfillment.SingleJob(a, variant)
		job.Key, job.ConnectionId, job.Settings = c.Id, c.Id, v.Settings
		if req.Host != nil {
			job.Key = orderKey(c, r, variant.Id)
		}
		p.Jobs = append(p.Jobs, job)
	}
	return p, nil
}

func operationInstance(cs []*pb.RouterConnection, j *pb.FulfillmentJob, r arr.Request, polling bool) (arr.Instance, bool) {
	if !validTitle(r) {
		return arr.Instance{}, false
	}
	for _, c := range cs {
		if c.GetId() == "" || c.Id != j.GetConnectionId() {
			continue
		}
		current := planningInstance(c)
		if polling {
			// An edit to the tier affects new submissions. Keep checking
			// accepted orders against the result in their saved plan.
			current.Is4K = j.GetVariantId() == "uhd"
		}
		if current.Kind != kindForMediaType(r.MediaType) || !matchesJob(c, current, j, r) {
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
		return in, positiveID(j.GetSettings().AsMap()["quality_profile_id"]) && strings.TrimSpace(in.RootFolder) != ""
	}
	return arr.Instance{}, false
}

func (*Server) Submit(ctx context.Context, req *pb.SubmitRequest) (*pb.SubmitResponse, error) {
	if req.GetHost() != nil || req.GetAcceptsNoWrite() || slices.ContainsFunc(req.GetOperations(), func(op *pb.FulfillmentOperation) bool {
		return fulfillment.UsesResults(op.GetJob())
	}) {
		if err := fulfillment.ValidateSubmission(req); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
	}
	r := descriptorToRequest(req.GetRequest())
	out := &pb.SubmitResponse{}
	for _, op := range req.GetOperations() {
		result := &pb.FulfillmentResult{TargetId: op.GetTargetId()}
		out.Results = append(out.Results, result)
		in, ok := operationInstance(req.GetConnections(), op.GetJob(), r, false)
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
		case err != nil && response.ExternalID != "":
			// Sonarr added the series or updated its monitoring before setup failed.
			result.Outcome = pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_ACCEPTED
			result.ExternalId, result.Status = response.ExternalID, "failed"
			result.Diagnostic = &pb.FulfillmentDiagnostic{Code: "setup", Message: seriesSetupFailed}
		case err != nil && response.ExternalStatus != "":
			result.Outcome = pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_UNCERTAIN
			result.Diagnostic = &pb.FulfillmentDiagnostic{Code: "uncertain", Message: "Could not confirm the order."}
		case errors.Is(err, arr.ErrPreflight):
			result.Outcome = pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED
			result.Diagnostic = &pb.FulfillmentDiagnostic{Code: "preflight", Message: "Could not verify the requested title and settings."}
			if arr.TemporaryServiceError(err) {
				result.Outcome = pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_RETRYABLE
				result.Diagnostic.Retryable = true
			}
		case errors.Is(err, arr.ErrChoiceConflict):
			result.Outcome = pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_REJECTED
			result.Diagnostic = &pb.FulfillmentDiagnostic{Code: "choices", Message: "The existing title uses a different quality profile or library folder."}
		case errors.Is(err, arr.ErrMonitoringRestore):
			result.Outcome = pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_UNCERTAIN
			result.Diagnostic = &pb.FulfillmentDiagnostic{Code: "monitoring", Message: "Check episode monitoring in Sonarr before retrying."}
		case errors.Is(err, arr.ErrStillAdding):
			result.Outcome = pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_RETRYABLE
			result.Diagnostic = &pb.FulfillmentDiagnostic{Code: "adding", Message: "Sonarr is still adding the series.", Retryable: true, RetryAfterSeconds: 30}
		case err != nil || response.ExternalID == "":
			result.Outcome = pb.FulfillmentOutcome_FULFILLMENT_OUTCOME_UNCERTAIN
			result.Diagnostic = &pb.FulfillmentDiagnostic{Code: "uncertain", Message: "Could not confirm the order."}
			if se, ok := errors.AsType[*httpclient.StatusError](err); ok && se.StatusCode >= 400 && se.StatusCode < 500 && se.StatusCode != http.StatusConflict && !arr.TemporaryServiceError(err) {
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
		in, ok := operationInstance(req.GetConnections(), op.GetJob(), r, true)
		if !ok || op.GetTargetId() == "" || op.GetExternalId() != "" && !positiveID(op.ExternalId) {
			continue
		}
		r.VerifyTitle = true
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
