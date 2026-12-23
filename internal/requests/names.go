package requests

import (
	"context"
	"sync"
	"time"

	"github.com/Silo-Community/silo-plugins-requests-arr/internal/arr"
)

const (
	// namesTimeout bounds asking servers for names: the list of rules waits.
	namesTimeout = 1500 * time.Millisecond
	// namesFresh is how long names are not asked for again, and namesRetry the
	// same for a server that did not answer.
	namesFresh = 10 * time.Second
	namesRetry = time.Minute
)

// serverNames are what a server calls the quality profiles and tags that rules
// know by number.
type serverNames struct {
	profiles, tags map[int]string
	next           time.Time // when to ask again
}

// names remembers them by the server's address.
type names struct {
	mu sync.Mutex
	of map[string]serverNames
}

// read returns the names of these servers, asking those it has not heard from
// lately. One that does not answer in time keeps the names it had.
func (n *names) read(ctx context.Context, now time.Time, servers map[string]*service) map[string]serverNames {
	ctx, cancel := context.WithTimeout(ctx, namesTimeout)
	defer cancel()
	out := make(map[string]serverNames, len(servers))
	var group sync.WaitGroup
	n.mu.Lock()
	for url, server := range servers {
		known := n.of[url]
		out[url] = known
		if now.Before(known.next) {
			continue
		}
		group.Go(func() {
			profiles, tags, err := askNames(ctx, server)
			if err != nil {
				known.next = now.Add(namesRetry)
			} else {
				known = serverNames{profiles, tags, now.Add(namesFresh)}
			}
			n.mu.Lock()
			defer n.mu.Unlock()
			if n.of == nil {
				n.of = map[string]serverNames{}
			}
			n.of[url], out[url] = known, known
		})
	}
	n.mu.Unlock()
	group.Wait()
	return out
}

func askNames(ctx context.Context, server *service) (profiles, tags map[int]string, err error) {
	client := arr.NewServiceClient(server.URL, server.APIKey)
	foundProfiles, err := arr.ListQualityProfiles(ctx, client)
	if err != nil {
		return nil, nil, err
	}
	foundTags, err := arr.ListTags(ctx, client)
	if err != nil {
		return nil, nil, err
	}
	profiles, tags = map[int]string{}, map[int]string{}
	for _, one := range foundProfiles {
		profiles[one.ID] = one.Name
	}
	for _, one := range foundTags {
		tags[one.ID] = one.Label
	}
	return profiles, tags, nil
}

// profile and tagged put what a rule sets into words, without the names when
// one of them is not known.
func (n serverNames) profile(id int) string {
	if name := n.profiles[id]; name != "" {
		return "quality profile " + name
	}
	return "different quality profile"
}

func (n serverNames) tagged(ids []int) string {
	var labels []string
	for _, id := range ids {
		label := n.tags[id]
		if label == "" {
			return "different tags"
		}
		labels = append(labels, label)
	}
	if len(labels) == 1 {
		return "tag " + labels[0]
	}
	return "tags " + joinWords(labels)
}
