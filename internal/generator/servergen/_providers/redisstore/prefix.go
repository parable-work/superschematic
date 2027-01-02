package redisstore

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/parable-work/superschematic/runtime/http/go/memorystore"
)

var _ memorystore.Prefixable = (*redisStore)(nil)

// WithPrefix returns a lightweight prefixed view sharing s's Redis client and
// subscriber connection under prefix (#923). Closing the view does not close s.
func (s *redisStore) WithPrefix(prefix string) memorystore.Store {
	return &prefixedRedisStore{base: s, prefix: prefix}
}

type prefixedRedisStore struct {
	base   *redisStore
	prefix string
}

var (
	_ memorystore.Store        = (*prefixedRedisStore)(nil)
	_ memorystore.MultiCounter = (*prefixedRedisStore)(nil)
	_ memorystore.Prefixable   = (*prefixedRedisStore)(nil)
)

func (p *prefixedRedisStore) Name() string    { return p.prefix }
func (p *prefixedRedisStore) Available() bool { return p.base.Available() }
func (p *prefixedRedisStore) Close() error    { return nil }

func (p *prefixedRedisStore) WithPrefix(prefix string) memorystore.Store {
	return &prefixedRedisStore{base: p.base, prefix: prefix}
}

func (p *prefixedRedisStore) DecodeFailed(ctx context.Context, declaration string) {
	p.base.DecodeFailed(ctx, declaration)
}

func (p *prefixedRedisStore) Publish(ctx context.Context, ref memorystore.Ref, data []byte) error {
	if err := memorystore.CheckRef(ref); err != nil {
		return err
	}
	if !p.base.Available() {
		p.base.metrics.Publish(ctx, ref.Declaration, memorystore.OutcomeUnavailable)
		return memorystore.ErrUnavailable
	}
	if len(data) > memorystore.MaxMessageBytes {
		p.base.metrics.Publish(ctx, ref.Declaration, memorystore.OutcomeTooLarge)
		return fmt.Errorf("memory store %s: a %s message is %d bytes, over the %d a message holds", p.prefix, ref.Declaration, len(data), memorystore.MaxMessageBytes)
	}
	err := p.base.client.Publish(ctx, memorystore.FullName(p.prefix, ref), data).Err()
	return p.base.result(ctx, ref, "publish", err)
}

func (p *prefixedRedisStore) Increment(ctx context.Context, ref memorystore.Ref, ttl time.Duration) (int64, error) {
	if err := p.base.ready(ctx, ref, memorystore.OpIncrement, ttl); err != nil {
		return 0, err
	}
	full := memorystore.FullName(p.prefix, ref)
	var count *redis.IntCmd
	_, err := p.base.client.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		count = pipe.Incr(ctx, full)
		return pipe.Process(ctx, redis.NewIntCmd(ctx, "pexpire", full, ttl.Milliseconds(), "nx"))
	})
	if err := p.base.result(ctx, ref, memorystore.OpIncrement, err); err != nil {
		return 0, err
	}
	return count.Val(), nil
}

func (p *prefixedRedisStore) Count(ctx context.Context, ref memorystore.Ref) (int64, error) {
	if err := p.base.ready(ctx, ref, memorystore.OpCount, 0); err != nil {
		return 0, err
	}
	value, err := p.base.client.Get(ctx, memorystore.FullName(p.prefix, ref)).Result()
	if errors.Is(err, redis.Nil) {
		p.base.metrics.Key(ctx, ref.Declaration, memorystore.OpCount, memorystore.OutcomeOK)
		return 0, nil
	}
	if err := p.base.result(ctx, ref, memorystore.OpCount, err); err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("memory store %s: count %s: the key holds no count", p.prefix, ref.Declaration)
	}
	return n, nil
}

func (p *prefixedRedisStore) Counts(ctx context.Context, refs ...memorystore.Ref) ([]int64, error) {
	names := make([]string, len(refs))
	for i, ref := range refs {
		if err := p.base.ready(ctx, ref, memorystore.OpCount, 0); err != nil {
			return nil, err
		}
		names[i] = memorystore.FullName(p.prefix, ref)
	}
	if len(refs) == 0 {
		return nil, nil
	}
	values, err := p.base.client.MGet(ctx, names...).Result()
	if err := p.base.results(ctx, refs, memorystore.OpCount, err); err != nil {
		return nil, err
	}
	counts := make([]int64, len(refs))
	for i, value := range values {
		if value == nil {
			continue
		}
		text, ok := value.(string)
		n, err := strconv.ParseInt(text, 10, 64)
		if !ok || err != nil {
			return nil, fmt.Errorf("memory store %s: count %s: the key holds no count", p.prefix, refs[i].Declaration)
		}
		counts[i] = n
	}
	return counts, nil
}

func (p *prefixedRedisStore) Claim(ctx context.Context, ref memorystore.Ref, ttl time.Duration) (bool, error) {
	if err := p.base.ready(ctx, ref, memorystore.OpClaim, ttl); err != nil {
		return false, err
	}
	token := rand.Text()
	cmd := redis.NewStringCmd(ctx, "set", memorystore.FullName(p.prefix, ref), token, "px", ttl.Milliseconds(), "nx", "get")
	_ = p.base.client.Process(ctx, cmd)
	previous, err := cmd.Result()
	switch {
	case errors.Is(err, redis.Nil):
		p.base.metrics.Key(ctx, ref.Declaration, memorystore.OpClaim, memorystore.OutcomeOK)
		return true, nil
	case err != nil:
		return false, p.base.result(ctx, ref, memorystore.OpClaim, err)
	}
	p.base.metrics.Key(ctx, ref.Declaration, memorystore.OpClaim, memorystore.OutcomeOK)
	return previous == token, nil
}

func (p *prefixedRedisStore) Delete(ctx context.Context, ref memorystore.Ref) error {
	if err := p.base.ready(ctx, ref, memorystore.OpDelete, 0); err != nil {
		return err
	}
	return p.base.result(ctx, ref, memorystore.OpDelete, p.base.client.Del(ctx, memorystore.FullName(p.prefix, ref)).Err())
}

func (p *prefixedRedisStore) Add(ctx context.Context, ref memorystore.Ref, member string, ttl time.Duration, maxMembers int) error {
	return p.base.setAdd(ctx, p.prefix, ref, member, ttl, maxMembers)
}

func (p *prefixedRedisStore) Remove(ctx context.Context, ref memorystore.Ref, member string) error {
	return p.base.setRemove(ctx, p.prefix, ref, member)
}

func (p *prefixedRedisStore) Members(ctx context.Context, ref memorystore.Ref, maxMembers int) ([]string, error) {
	return p.base.setMembers(ctx, p.prefix, ref, maxMembers)
}

func (p *prefixedRedisStore) Subscribe(ctx context.Context, ref memorystore.Ref, h func(context.Context, []byte)) (memorystore.Subscription, error) {
	if err := memorystore.CheckRef(ref); err != nil {
		return nil, err
	}
	if h == nil {
		return nil, fmt.Errorf("memory store %s: subscribe to %s with no handler", p.prefix, ref.Declaration)
	}
	if p.base.closed.Load() {
		return nil, memorystore.ErrUnavailable
	}
	full := memorystore.FullName(p.prefix, ref)
	var confirmed chan struct{}
	if p.base.Available() {
		confirmed = p.base.await(full)
	}
	id, first := p.base.fanout.Add(full, ref.Declaration, h)
	if first {
		p.base.wake()
	}
	if confirmed != nil {
		if first {
			timer := time.NewTimer(p.base.tm.Op)
			select {
			case <-confirmed:
			case <-timer.C:
			case <-ctx.Done():
			case <-p.base.ctx.Done():
			}
			timer.Stop()
		}
		p.base.unawait(full, confirmed)
	}
	return memorystore.NewSubscription(func() error {
		if p.base.fanout.Remove(full, id) {
			p.base.wake()
		}
		return nil
	}), nil
}
