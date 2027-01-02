package tenancy

import (
	"context"
	"sync"
	"time"
)

const (
	hostTTL        = 2 * time.Second
	maxCachedHosts = 1024
)

// cacheHosts belongs to one middleware and therefore one resolver. Cache
// only successful routing decisions, never a membership or authorization.
// Start the TTL before the lookup so a slow response can't extend it.
func cacheHosts(lookup HostLookup, now func() time.Time) HostLookup {
	type entry struct {
		tenant string
		until  time.Time
	}
	var mu sync.Mutex
	hosts := make(map[string]entry)
	return func(ctx context.Context, host string) (string, bool, error) {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		start := now()
		mu.Lock()
		prev := hosts[host]
		mu.Unlock()
		if start.Before(prev.until) {
			return prev.tenant, true, nil
		}

		id, found, err := lookup(ctx, host)
		if err != nil || !found || CheckTenantID(id) != nil {
			return id, found, err
		}
		until := start.Add(hostTTL)
		mu.Lock()
		if current, ok := hosts[host]; !ok || current.until.Before(until) {
			if !ok && len(hosts) >= maxCachedHosts {
				// Any entry can be evicted. The resolver remains authoritative.
				for key := range hosts {
					delete(hosts, key)
					break
				}
			}
			hosts[host] = entry{id, until}
		}
		mu.Unlock()
		return id, true, nil
	}
}
