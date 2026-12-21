package router

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"strings"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr"
	pb "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/fulfillment"
)

// Imported 4K destinations may have only the old default flag. A new
// connection still has to set both flags to declare itself the 4K default.
func planningInstance(c *pb.RouterConnection) arr.Instance {
	in := instanceFromConnection(c)
	in.Is4K = in.Is4K || in.IsDefault4K
	return in
}

func offer(in arr.Instance, negotiated bool) *pb.FulfillmentVariant {
	v := &pb.FulfillmentVariant{Id: "standard", Label: "Standard", IsDefault: true}
	if in.Is4K {
		v.Id, v.Label = "uhd", "4K"
	}
	if !negotiated {
		v.Is_4K = in.Is4K
		return v
	}
	// All connections offering the same result make the same promise.
	// A file from the 4K destination cannot complete the Standard order.
	v.ResultId, v.Requestable = v.Id, true
	if in.Is4K {
		v.Attributes = &pb.FulfillmentAttributes{Height: 2160}
	} else {
		v.Attributes = &pb.FulfillmentAttributes{MaxHeight: 2159}
	}
	return v
}

func matchesAction(host *pb.FulfillmentHost, a *pb.FulfillmentAction, v *pb.FulfillmentVariant) bool {
	return fulfillment.ValidateAction(host, a) == nil &&
		(a.GetVariantId() == "" || a.VariantId == v.Id) && a.GetResultId() == v.ResultId &&
		fulfillment.EqualRequirements(a.GetAttributes(), v.Attributes)
}

func validTitle(r arr.Request) bool {
	return r.MediaType == arr.MediaTypeMovie && r.TMDBID > 0 ||
		r.MediaType == arr.MediaTypeSeries && r.TVDBID != nil && *r.TVDBID > 0
}

func destinationAddress(c *pb.RouterConnection) string {
	address := strings.TrimRight(strings.TrimSpace(c.BaseUrl), "/")
	if address == "" {
		return c.Id
	}
	u, err := url.Parse(address)
	if err != nil {
		return address
	}
	u.Host = strings.ToLower(u.Host)
	switch u.Scheme {
	case "http":
		u.Host = strings.TrimSuffix(u.Host, ":80")
	case "https":
		u.Host = strings.TrimSuffix(u.Host, ":443")
	}
	return u.String()
}

// Arr manages a shared collection. Bind its destination and title scope
// without saving the endpoint or credentials.
// The host can replan corrected settings under the same job identity.
func orderKey(c *pb.RouterConnection, r arr.Request, variant string) string {
	b, _ := json.Marshal([]any{destinationAddress(c), c.Id, variant, r.MediaType, r.TMDBID, r.TVDBID, r.Seasons, r.SeasonDetails})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func matchesJob(c *pb.RouterConnection, in arr.Instance, j *pb.FulfillmentJob, r arr.Request) bool {
	v := offer(in, fulfillment.UsesResults(j))
	if j.VariantId != v.Id || j.Recovery != nil {
		return false
	}
	if v.ResultId == "" {
		// Older hosts may project the 4K flag into an exact height after planning.
		return j.Key == "" || j.Key == c.Id
	}
	return j.ResultId == v.ResultId && fulfillment.EqualRequirements(j.Attributes, v.Attributes) && j.Key == orderKey(c, r, v.Id)
}
