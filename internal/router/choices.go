package router

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr"
	pb "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/httpclient"
	"google.golang.org/protobuf/types/known/structpb"
)

func requestFields() []*pb.AdminFormField {
	return []*pb.AdminFormField{
		{Key: "quality_profile_id", Label: "Quality profile", Control: pb.AdminFormControl_ADMIN_FORM_CONTROL_SELECT, Required: true},
		{Key: "root_folder", Label: "Library folder", Control: pb.AdminFormControl_ADMIN_FORM_CONTROL_SELECT, Required: true},
	}
}

// Use stable folder paths only between Silo and Arr. The public label never
// contains the directory layout, free space, or other server details.
func loadRequestFields(ctx context.Context, in arr.Instance, fields []*pb.AdminFormField, uhd *bool) error {
	ctx, cancel := context.WithTimeout(ctx, validateDetectTimeout)
	defer cancel()
	client := httpclient.New(in.BaseURL, in.APIKeyRef, nil)
	profiles, err := arr.ListQualityProfiles(ctx, client, uhd)
	if err != nil {
		return err
	}
	roots, err := arr.ListRootFolders(ctx, client)
	if err != nil {
		return err
	}
	for _, p := range profiles {
		if p.ID > 0 && strings.TrimSpace(p.Name) != "" {
			fields[0].Options = append(fields[0].Options, &pb.AdminFormOption{Value: itoa(p.ID), Label: strings.TrimSpace(p.Name)})
		}
	}
	for i, root := range roots {
		if strings.TrimSpace(root.Path) != "" {
			fields[1].Options = append(fields[1].Options, &pb.AdminFormOption{Value: root.Path, Label: "Folder " + itoa(i+1)})
		}
	}
	return nil
}

func describeRequestFields(ctx context.Context, req *pb.DescribeConnectionRequest, in arr.Instance, d *pb.DescribeConnectionResponse) {
	fields := requestFields()
	d.RequesterFields, d.ApproverFields = fields, fields
	a := req.GetAction()
	if a == nil {
		return
	}
	if err := loadRequestFields(ctx, in, fields, &in.Is4K); err != nil {
		d.Diagnostics = []*pb.FulfillmentDiagnostic{{Code: "options", Message: "Could not check the server options.", Retryable: true}}
		return
	}
	cfg := preset(req.Connection, a, descriptorToRequest(req.Request), req.Source == "standard", req.Host != nil).GetConfig().AsMap()
	overrides := a.Overrides.AsMap()
	for _, f := range fields {
		value, ok := overrides[f.Key]
		if !ok {
			value = cfg[f.Key]
		}
		for _, o := range f.Options {
			if o.Value == fmt.Sprint(value) {
				f.DefaultValue = structpb.NewStringValue(o.Value)
				break
			}
		}
	}
}

func applyChoices(ctx context.Context, in arr.Instance, choices map[string]any, settings map[string]any, v *pb.ValidateDestinationResponse) {
	if len(choices) == 0 {
		return
	}
	fields := requestFields()
	tier := &in.Is4K
	if settings["locked_profile"] == true {
		tier = nil
	}
	if err := loadRequestFields(ctx, in, fields, tier); err != nil {
		v.Diagnostics = []*pb.FulfillmentDiagnostic{{Code: "options", Message: "Could not check the server options.", Retryable: true}}
		return
	}
	if _, chosen := choices["quality_profile_id"]; !chosen {
		// Submit also checks that the locked ID still exists. Keep it
		// separate from a profile the user explicitly chose.
		settings["locked_profile"] = true
	}
	if _, chosen := choices["root_folder"]; !chosen {
		settings["locked_folder"] = true
	}
	for _, f := range fields {
		value, ok := choices[f.Key]
		if !ok {
			continue
		}
		delete(choices, f.Key)
		if !slices.ContainsFunc(f.Options, func(o *pb.AdminFormOption) bool { return o.Value == value }) {
			v.FieldErrors[f.Key] = "Choose a current value on this server."
			continue
		}
		if f.Key == "quality_profile_id" {
			settings[f.Key] = atoiSafe(value.(string))
		} else {
			settings[f.Key] = value
		}
	}
	for key := range choices {
		v.FieldErrors[key] = "This setting cannot be selected."
	}
	// Recheck these orders immediately before submission. Legacy and locked
	// plans need no extra provider requests.
	settings["validate_choices"] = true
}
