// Package redisstore implements memory stores on Redis or Valkey (D75).
//
// The code works without the store. Opening never fails for a server that
// is down: the store pings once within a second, then pings every two
// seconds while it is up and with a jittered backoff from 100ms to five
// seconds while it is down, and every call but Subscribe returns
// memorystore.ErrUnavailable at once while it is unavailable. Subscribe
// never touches the network: it records the channel and wakes the
// subscriber goroutine, which subscribes after each connect, as the
// TypeScript and Rust runtimes do. While the store is up it waits up to
// 500ms for the server to confirm; while it is down it returns at once,
// and it refuses only once the store is closed. An operation has 500ms,
// and one retry covers a stale pooled connection. A call that finds every
// pooled connection busy for that long fails alone and leaves the store
// up. A field that
// is unset, or whose connection the store cannot use (a CA that holds no
// certificate, say), is a disabled store, which the process runs with
// after one log line. Readiness never waits for a store.
//
// The client sends no CLIENT command, since a managed server refuses
// CLIENT SETNAME and go-redis fails a connection the server refuses it on,
// and asks for no maintenance notifications. A rediss URL is TLS 1.2 or
// later, verified against the connection's CA. With auth iam each new
// connection authenticates as the workload's account, with the access
// token the metadata server gives as the password of user default. A
// process holds one subscriber connection per store, which pings after
// 15s without a message and is replaced, subscribed again to every
// channel, when no reply comes within the next 15s, so a connection that
// went silent without closing is found. A message over 64 KiB is refused
// before it is sent. No log line holds a URL, a token, a part or a set's
// member: go-redis's own lines go through the runtime's redacting logger.
//
// A set is a sorted set under the key's name, each member scored by its
// expiry in Unix milliseconds on this process's clock, since the server
// has no expiry per member and the store runs no script on it. An add is
// one MULTI: ZREMRANGEBYSCORE of the expired, ZADD, ZREMRANGEBYRANK down
// to maxMembers, which drops the lowest scores and of equal scores the
// lowest members, and PEXPIRE of the whole key. A read is ZRANGE BYSCORE
// REV from +inf down to past now, at most maxMembers, sorted here by byte
// order; a remove is ZREM.
package redisstore

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/maintnotifications"
	"go.uber.org/zap"

	"github.com/parable-work/superschematic/runtime/http/go/memorystore"
	"github.com/parable-work/superschematic/runtime/http/go/stackconfig"
)

// installRedisLog sends go-redis's own lines, which name no client,
// through the runtime's redacting logger, once per process.
var installRedisLog sync.Once

// Open opens service's memory store from the field named field,
// conn, which the API's config read: on Redis, or Disabled when the field
// is unset, or when its connection is one the store cannot use, after one
// log line. It never fails: a store whose server is down reconnects in the
// background.
func Open(ctx context.Context, logger *zap.Logger, kind, service, field string, conn stackconfig.MemoryStore) memorystore.Store {
	logger = logger.With(zap.String("memoryStore", service))
	if !conn.Enabled() {
		logger.Info("the memory store is disabled: its field is unset", zap.String("field", field))
		return memorystore.Disabled(service)
	}
	store, err := openRedisStore(ctx, logger, conn, memorystore.Timings{}, "")
	if err != nil {
		logger.Error("the memory store's connection is refused, so the "+kind+" runs without it", zap.String("field", field), zap.String("error", memorystore.RedactError(err)))
		return memorystore.Disabled(service)
	}
	return store
}

// redisStore is a memory store on Redis or Valkey.
type redisStore struct {
	prefix  string
	client  *redis.Client
	logger  *zap.Logger
	tm      memorystore.Timings
	watch   *memorystore.Watch
	metrics *memorystore.Metrics
	fanout  *memorystore.Fanout
	release func()

	// now is the clock a set member's expiry is written and read by.
	now func() time.Time

	// kick wakes the subscriber goroutine when the fanout's channels
	// change; it alone touches the subscriber connection. waiters are the
	// Subscribe calls that wait for the server to confirm a channel.
	kick    chan struct{}
	waitMu  sync.Mutex
	waiters map[string][]chan struct{}

	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closed    atomic.Bool
	closeOnce sync.Once
}

var (
	_ memorystore.Store        = (*redisStore)(nil)
	_ memorystore.MultiCounter = (*redisStore)(nil)
)

// openRedisStore opens conn with the timings tm, the defaults where zero,
// asking metadataHost for an access token with auth iam, or
// GCE_METADATA_HOST's when it is empty. It refuses a connection it cannot
// use, and never one whose server is down.
func openRedisStore(ctx context.Context, logger *zap.Logger, conn stackconfig.MemoryStore, tm memorystore.Timings, metadataHost string) (*redisStore, error) {
	tm = tm.OrDefault()
	prefix, err := memorystore.Prefix(conn.Store, conn.Member)
	if err != nil {
		return nil, err
	}
	opts, host, err := redisOptions(conn, tm, metadataHost)
	if err != nil {
		return nil, err
	}
	installRedisLog.Do(func() { redis.SetLogger(memorystore.ClientLog) })
	s := &redisStore{
		prefix:  prefix,
		client:  redis.NewClient(opts),
		logger:  logger.With(zap.String("prefix", prefix), zap.String("host", host)),
		tm:      tm,
		fanout:  memorystore.NewFanout(logger),
		now:     time.Now,
		kick:    make(chan struct{}, 1),
		waiters: map[string][]chan struct{}{},
	}
	s.release = memorystore.ClientLog.Add(s.logger)
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.watch = memorystore.NewWatch(s.ping, s.changed, tm)
	s.metrics = memorystore.NewMetrics(nil, prefix, s.Available)
	if !s.watch.Start(ctx) {
		s.logger.Warn("the memory store is unavailable at open; it reconnects in the background")
	}
	s.wg.Add(1)
	go s.subscriber()
	return s, nil
}

// ping is the health ping. A pool whose every connection is busy is no
// sign of a server that is down: those connections fail on their own
// when it is.
func (s *redisStore) ping(ctx context.Context) error {
	err := s.client.Ping(ctx).Err()
	if errors.Is(err, redis.ErrPoolTimeout) {
		return nil
	}
	return err
}

// redisOptions are go-redis's options for conn, and the host its log
// lines name in place of the URL.
func redisOptions(conn stackconfig.MemoryStore, tm memorystore.Timings, metadataHost string) (*redis.Options, string, error) {
	u, err := url.Parse(conn.URL)
	if err != nil {
		return nil, "", errors.New("the URL does not parse")
	}
	if u.User != nil {
		return nil, "", errors.New("the URL holds a user or a password; a memory store's connection holds no credential")
	}
	opts, err := redis.ParseURL(conn.URL)
	if err != nil {
		return nil, "", errors.New("the URL is no Redis URL")
	}
	if conn.TLS() {
		if opts.TLSConfig == nil || opts.TLSConfig.InsecureSkipVerify {
			return nil, "", errors.New("a rediss URL is verified, against the connection's CA")
		}
		opts.TLSConfig.MinVersion = tls.VersionTLS12
		if conn.CA != "" {
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM([]byte(conn.CA)) {
				return nil, "", errors.New("the CA holds no PEM certificate")
			}
			opts.TLSConfig.RootCAs = pool
		}
	} else if conn.CA != "" {
		return nil, "", errors.New("a CA is set with a redis URL; a CA verifies a rediss server")
	}
	switch conn.Auth {
	case stackconfig.AuthIAM:
		if !conn.TLS() {
			return nil, "", errors.New("auth iam sends an access token, which travels only over rediss")
		}
		tokens := memorystore.NewMetadataTokens(nil, metadataHost, memorystore.ClientLog.AddSecret)
		opts.CredentialsProviderContext = tokens.Credentials
	case stackconfig.AuthNone, "":
	default:
		return nil, "", fmt.Errorf("auth %q is neither iam nor none", conn.Auth)
	}
	// A managed server refuses CLIENT, and go-redis fails a connection the
	// server refuses CLIENT SETNAME on: no connection is named, and CLIENT
	// SETINFO is not sent.
	opts.ClientName = ""
	opts.DisableIdentity = true
	opts.MaintNotificationsConfig = &maintnotifications.Config{Mode: maintnotifications.ModeDisabled}
	opts.DialTimeout = tm.Dial
	opts.ReadTimeout = tm.Op
	opts.WriteTimeout = tm.Op
	opts.PoolTimeout = tm.Op
	opts.ContextTimeoutEnabled = true
	// One retry covers a stale pooled connection after a failover; more
	// would hold a caller while the server is down.
	opts.MaxRetries = 1
	opts.MinRetryBackoff = memoryStoreRetryBackoff
	opts.MaxRetryBackoff = 8 * memoryStoreRetryBackoff
	return opts, u.Hostname(), nil
}

// memoryStoreRetryBackoff is the shortest wait before the one retry.
const memoryStoreRetryBackoff = 8 * time.Millisecond

// changed logs each change of the connection's state.
func (s *redisStore) changed(up bool, cause error) {
	if up {
		s.logger.Info("the memory store is connected")
		return
	}
	s.logger.Warn("the memory store is unavailable; it reconnects in the background", zap.String("error", memorystore.RedactError(cause)))
}

func (s *redisStore) Name() string { return s.prefix }

func (s *redisStore) Available() bool { return !s.closed.Load() && s.watch.Available() }

// DecodeFailed counts a message of declaration a typed channel dropped.
func (s *redisStore) DecodeFailed(ctx context.Context, declaration string) {
	s.metrics.DecodeFailure(ctx, declaration)
}

func (s *redisStore) Publish(ctx context.Context, ref memorystore.Ref, data []byte) error {
	if err := memorystore.CheckRef(ref); err != nil {
		return err
	}
	if !s.Available() {
		s.metrics.Publish(ctx, ref.Declaration, memorystore.OutcomeUnavailable)
		return memorystore.ErrUnavailable
	}
	if len(data) > memorystore.MaxMessageBytes {
		s.metrics.Publish(ctx, ref.Declaration, memorystore.OutcomeTooLarge)
		return fmt.Errorf("memory store %s: a %s message is %d bytes, over the %d a message holds", s.prefix, ref.Declaration, len(data), memorystore.MaxMessageBytes)
	}
	err := s.client.Publish(ctx, memorystore.FullName(s.prefix, ref), data).Err()
	return s.result(ctx, ref, "publish", err)
}

func (s *redisStore) Increment(ctx context.Context, ref memorystore.Ref, ttl time.Duration) (int64, error) {
	if err := s.ready(ctx, ref, memorystore.OpIncrement, ttl); err != nil {
		return 0, err
	}
	full := memorystore.FullName(s.prefix, ref)
	var count *redis.IntCmd
	// INCR and PEXPIRE NX in one transaction, so no client sees a count
	// without an expiry. NX sets the expiry only on a key that has none:
	// the one this INCR created.
	_, err := s.client.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		count = pipe.Incr(ctx, full)
		return pipe.Process(ctx, redis.NewIntCmd(ctx, "pexpire", full, ttl.Milliseconds(), "nx"))
	})
	if err := s.result(ctx, ref, memorystore.OpIncrement, err); err != nil {
		return 0, err
	}
	return count.Val(), nil
}

func (s *redisStore) Count(ctx context.Context, ref memorystore.Ref) (int64, error) {
	if err := s.ready(ctx, ref, memorystore.OpCount, 0); err != nil {
		return 0, err
	}
	value, err := s.client.Get(ctx, memorystore.FullName(s.prefix, ref)).Result()
	if errors.Is(err, redis.Nil) {
		s.metrics.Key(ctx, ref.Declaration, memorystore.OpCount, memorystore.OutcomeOK)
		return 0, nil
	}
	if err := s.result(ctx, ref, memorystore.OpCount, err); err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("memory store %s: count %s: the key holds no count", s.prefix, ref.Declaration)
	}
	return n, nil
}

// Counts reads the counters refs name in one MGET: the shared rate limit's
// two windows in one round trip.
func (s *redisStore) Counts(ctx context.Context, refs ...memorystore.Ref) ([]int64, error) {
	names := make([]string, len(refs))
	for i, ref := range refs {
		if err := s.ready(ctx, ref, memorystore.OpCount, 0); err != nil {
			return nil, err
		}
		names[i] = memorystore.FullName(s.prefix, ref)
	}
	if len(refs) == 0 {
		return nil, nil
	}
	values, err := s.client.MGet(ctx, names...).Result()
	if err := s.results(ctx, refs, memorystore.OpCount, err); err != nil {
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
			return nil, fmt.Errorf("memory store %s: count %s: the key holds no count", s.prefix, refs[i].Declaration)
		}
		counts[i] = n
	}
	return counts, nil
}

func (s *redisStore) Claim(ctx context.Context, ref memorystore.Ref, ttl time.Duration) (bool, error) {
	if err := s.ready(ctx, ref, memorystore.OpClaim, ttl); err != nil {
		return false, err
	}
	// SET NX PX with GET and a token of the call's own: when go-redis
	// retries a call whose first try set the key, the retry reads its own
	// token back, so the call that made the claim still gets true.
	token := rand.Text()
	cmd := redis.NewStringCmd(ctx, "set", memorystore.FullName(s.prefix, ref), token, "px", ttl.Milliseconds(), "nx", "get")
	_ = s.client.Process(ctx, cmd)
	previous, err := cmd.Result()
	switch {
	case errors.Is(err, redis.Nil):
		s.metrics.Key(ctx, ref.Declaration, memorystore.OpClaim, memorystore.OutcomeOK)
		return true, nil
	case err != nil:
		return false, s.result(ctx, ref, memorystore.OpClaim, err)
	}
	s.metrics.Key(ctx, ref.Declaration, memorystore.OpClaim, memorystore.OutcomeOK)
	return previous == token, nil
}

func (s *redisStore) Delete(ctx context.Context, ref memorystore.Ref) error {
	if err := s.ready(ctx, ref, memorystore.OpDelete, 0); err != nil {
		return err
	}
	return s.result(ctx, ref, memorystore.OpDelete, s.client.Del(ctx, memorystore.FullName(s.prefix, ref)).Err())
}

func (s *redisStore) Add(ctx context.Context, ref memorystore.Ref, member string, ttl time.Duration, maxMembers int) error {
	return s.setAdd(ctx, s.prefix, ref, member, ttl, maxMembers)
}

func (s *redisStore) Remove(ctx context.Context, ref memorystore.Ref, member string) error {
	return s.setRemove(ctx, s.prefix, ref, member)
}

func (s *redisStore) Members(ctx context.Context, ref memorystore.Ref, maxMembers int) ([]string, error) {
	return s.setMembers(ctx, s.prefix, ref, maxMembers)
}

// setAdd adds member to the set ref names under prefix, or renews it, in
// one transaction: no client sees the set over maxMembers, or without an
// expiry. A retry writes the same score again.
func (s *redisStore) setAdd(ctx context.Context, prefix string, ref memorystore.Ref, member string, ttl time.Duration, maxMembers int) error {
	if err := s.ready(ctx, ref, memorystore.OpAdd, ttl); err != nil {
		return err
	}
	if err := memorystore.CheckMember(ref, member); err != nil {
		return err
	}
	if err := memorystore.CheckMaxMembers(maxMembers); err != nil {
		return err
	}
	full := memorystore.FullName(prefix, ref)
	now := s.now().UnixMilli()
	_, err := s.client.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		// The members whose expiry has passed, then the member with its
		// expiry as its score, then every member past maxMembers from the
		// lowest score up, of equal scores the lowest member first.
		pipe.ZRemRangeByScore(ctx, full, "-inf", strconv.FormatInt(now, 10))
		_ = pipe.Process(ctx, redis.NewIntCmd(ctx, "zadd", full, now+ttl.Milliseconds(), member))
		pipe.ZRemRangeByRank(ctx, full, 0, int64(-(maxMembers + 1)))
		return pipe.Process(ctx, redis.NewIntCmd(ctx, "pexpire", full, ttl.Milliseconds()))
	})
	return s.result(ctx, ref, memorystore.OpAdd, err)
}

func (s *redisStore) setRemove(ctx context.Context, prefix string, ref memorystore.Ref, member string) error {
	if err := s.ready(ctx, ref, memorystore.OpRemove, 0); err != nil {
		return err
	}
	if err := memorystore.CheckMember(ref, member); err != nil {
		return err
	}
	return s.result(ctx, ref, memorystore.OpRemove, s.client.ZRem(ctx, memorystore.FullName(prefix, ref), member).Err())
}

// setMembers reads the members whose score is past now, from the highest
// score down, at most maxMembers, and answers them in byte order.
func (s *redisStore) setMembers(ctx context.Context, prefix string, ref memorystore.Ref, maxMembers int) ([]string, error) {
	if err := s.ready(ctx, ref, memorystore.OpMembers, 0); err != nil {
		return nil, err
	}
	if err := memorystore.CheckMaxMembers(maxMembers); err != nil {
		return nil, err
	}
	cmd := redis.NewStringSliceCmd(ctx, "zrange", memorystore.FullName(prefix, ref), "+inf", "("+strconv.FormatInt(s.now().UnixMilli(), 10), "byscore", "rev", "limit", 0, maxMembers)
	_ = s.client.Process(ctx, cmd)
	members, err := cmd.Result()
	if err := s.result(ctx, ref, memorystore.OpMembers, err); err != nil {
		return nil, err
	}
	if members == nil {
		members = []string{}
	}
	slices.Sort(members)
	return members, nil
}

func (s *redisStore) Subscribe(ctx context.Context, ref memorystore.Ref, h func(context.Context, []byte)) (memorystore.Subscription, error) {
	if err := memorystore.CheckRef(ref); err != nil {
		return nil, err
	}
	if h == nil {
		return nil, fmt.Errorf("memory store %s: subscribe to %s with no handler", s.prefix, ref.Declaration)
	}
	if s.closed.Load() {
		return nil, memorystore.ErrUnavailable
	}
	full := memorystore.FullName(s.prefix, ref)
	var confirmed chan struct{}
	if s.Available() {
		confirmed = s.await(full)
	}
	id, first := s.fanout.Add(full, ref.Declaration, h)
	if first {
		s.wake()
	}
	if confirmed != nil {
		// The store is up: wait a little for the server to confirm, so a
		// message published next reaches h. A store that is down holds
		// the subscription and returns at once; the subscriber goroutine
		// subscribes when it connects.
		if first {
			timer := time.NewTimer(s.tm.Op)
			select {
			case <-confirmed:
			case <-timer.C:
			case <-ctx.Done():
			case <-s.ctx.Done():
			}
			timer.Stop()
		}
		s.unawait(full, confirmed)
	}
	return memorystore.NewSubscription(func() error {
		if s.fanout.Remove(full, id) {
			s.wake()
		}
		return nil
	}), nil
}

// wake tells the subscriber goroutine that the fanout's channels changed.
func (s *redisStore) wake() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// await is closed once the server confirms the channel full.
func (s *redisStore) await(full string) chan struct{} {
	ch := make(chan struct{})
	s.waitMu.Lock()
	s.waiters[full] = append(s.waiters[full], ch)
	s.waitMu.Unlock()
	return ch
}

// unawait drops ch from full's waiters, when the server has not confirmed
// it yet.
func (s *redisStore) unawait(full string, ch chan struct{}) {
	s.waitMu.Lock()
	defer s.waitMu.Unlock()
	waiting := s.waiters[full]
	for i, w := range waiting {
		if w == ch {
			waiting = append(waiting[:i], waiting[i+1:]...)
			break
		}
	}
	if len(waiting) == 0 {
		delete(s.waiters, full)
	} else {
		s.waiters[full] = waiting
	}
}

// confirm wakes every Subscribe that waits for the channel full.
func (s *redisStore) confirm(full string) {
	s.waitMu.Lock()
	waiting := s.waiters[full]
	delete(s.waiters, full)
	s.waitMu.Unlock()
	for _, ch := range waiting {
		close(ch)
	}
}

// errNoPong is the cause of a subscriber connection that sent a ping and
// heard nothing for a whole idle window: a connection that went silent
// without closing, which the kernel may not fail for many minutes.
var errNoPong = errors.New("the subscriber connection did not answer its ping")

// subscriber holds the one subscriber connection while any channel has a
// handler, and replaces it, with backoff, when it fails or goes silent,
// until the store closes. It alone touches the connection, so neither
// Subscribe nor a subscription's Close waits for a dial.
func (s *redisStore) subscriber() {
	defer s.wg.Done()
	backoff := s.tm.MinBackoff
	for {
		for len(s.fanout.Channels()) == 0 {
			select {
			case <-s.ctx.Done():
				return
			case <-s.kick:
			}
		}
		heard, err := s.subscribeConnection()
		if s.ctx.Err() != nil {
			return
		}
		if err == nil {
			// Every channel was closed: wait for the next.
			backoff = s.tm.MinBackoff
			continue
		}
		s.logger.Debug("the memory store's subscriber connection failed; it reconnects", zap.String("error", memorystore.RedactError(err)))
		if heard {
			backoff = s.tm.MinBackoff
		}
		if !memorystore.Sleep(s.ctx, memorystore.Jitter(backoff)) {
			return
		}
		backoff = memorystore.NextBackoff(backoff, s.tm.MaxBackoff)
	}
}

// subscribeConnection opens a subscriber connection, subscribes to every
// channel of the fanout, and serves it until it fails, whose cause it
// returns, or no channel is left or the store closes, nil. heard reports
// whether the connection read anything.
func (s *redisStore) subscribeConnection() (heard bool, err error) {
	pubsub := s.client.Subscribe(s.ctx)
	defer pubsub.Close()
	subscribed := map[string]bool{}
	select {
	case <-s.kick:
	default:
	}
	if err := s.subscribeTo(pubsub, subscribed); err != nil || len(subscribed) == 0 {
		return false, err
	}

	// The reader reads the connection, which a ping proves; pubsub.Close
	// ends a read that would wait forever.
	events := make(chan any, 64)
	done := make(chan struct{})
	defer close(done)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			msg, err := pubsub.Receive(s.ctx)
			var event any = msg
			if err != nil {
				event = err
			}
			select {
			case events <- event:
			case <-done:
				return
			}
			if err != nil {
				return
			}
		}
	}()

	idle := time.NewTimer(s.tm.ReceiveIdle)
	defer idle.Stop()
	pinged := false
	for {
		select {
		case <-s.ctx.Done():
			return heard, nil
		case <-s.kick:
			if err := s.subscribeTo(pubsub, subscribed); err != nil {
				return heard, err
			}
			if len(subscribed) == 0 {
				return heard, nil
			}
		case event := <-events:
			switch m := event.(type) {
			case error:
				return heard, m
			case *redis.Subscription:
				if m.Kind == "subscribe" {
					s.confirm(m.Channel)
				}
			case *redis.Message:
				if declaration, ok := s.fanout.Deliver(s.ctx, m.Channel, []byte(m.Payload)); ok {
					s.metrics.Receive(s.ctx, declaration)
				}
			}
			heard, pinged = true, false
			idle.Reset(s.tm.ReceiveIdle)
		case <-idle.C:
			if pinged {
				if len(events) > 0 {
					// A slow handler held the loop: read what came first.
					idle.Reset(s.tm.ReceiveIdle)
					continue
				}
				return heard, errNoPong
			}
			// An idle connection: a ping proves it, and its reply must
			// come within the next idle window.
			ctx, cancel := context.WithTimeout(s.ctx, s.tm.Ping)
			err := pubsub.Ping(ctx)
			cancel()
			if err != nil {
				return heard, err
			}
			pinged = true
			idle.Reset(s.tm.ReceiveIdle)
		}
	}
}

// subscribeTo makes the connection's channels the fanout's: it subscribes
// to each channel subscribed lacks and unsubscribes from each it holds
// that no handler has, and records the result in subscribed. The first
// call dials.
func (s *redisStore) subscribeTo(pubsub *redis.PubSub, subscribed map[string]bool) error {
	want := s.fanout.Channels()
	var add, drop []string
	for _, name := range want {
		if subscribed[name] {
			// Already on the server: a Subscribe that waits for it has
			// its confirmation.
			s.confirm(name)
		} else {
			add = append(add, name)
		}
	}
	for name := range subscribed {
		if !slices.Contains(want, name) {
			drop = append(drop, name)
		}
	}
	ctx, cancel := context.WithTimeout(s.ctx, s.tm.Dial+s.tm.Op)
	defer cancel()
	if len(add) > 0 {
		if err := pubsub.Subscribe(ctx, add...); err != nil {
			return err
		}
		for _, name := range add {
			subscribed[name] = true
		}
	}
	if len(drop) > 0 {
		if err := pubsub.Unsubscribe(ctx, drop...); err != nil {
			return err
		}
		for _, name := range drop {
			delete(subscribed, name)
		}
	}
	return nil
}

// Close closes the subscriber connection and the pool, and stops the
// health ping.
func (s *redisStore) Close() error {
	var err error
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		s.cancel()
		err = s.client.Close()
		s.wg.Wait()
		s.watch.Stop()
		s.metrics.Close()
		s.release()
	})
	return err
}

// ready refuses a ref the definitions did not build and a TTL out of
// bounds, and a call while the store is unavailable.
func (s *redisStore) ready(ctx context.Context, ref memorystore.Ref, op string, ttl time.Duration) error {
	if err := memorystore.CheckRef(ref); err != nil {
		return err
	}
	if op == memorystore.OpIncrement || op == memorystore.OpClaim || op == memorystore.OpAdd {
		if err := memorystore.CheckTTL(ttl); err != nil {
			return err
		}
	}
	if !s.Available() {
		s.metrics.Key(ctx, ref.Declaration, op, memorystore.OutcomeUnavailable)
		return memorystore.ErrUnavailable
	}
	return nil
}

// result counts a call's outcome and wraps its error. A connection error
// wraps ErrUnavailable and marks the store down; a reply the server
// refused leaves it up, as does a pool whose every connection stayed busy
// for the call's wait, which wraps ErrUnavailable so the caller falls
// back for that call alone.
func (s *redisStore) result(ctx context.Context, ref memorystore.Ref, op string, err error) error {
	return s.results(ctx, []memorystore.Ref{ref}, op, err)
}

// results is result for a call on each of refs, whose error names the
// first.
func (s *redisStore) results(ctx context.Context, refs []memorystore.Ref, op string, err error) error {
	record := func(outcome string) {
		for _, ref := range refs {
			if op == "publish" {
				s.metrics.Publish(ctx, ref.Declaration, outcome)
			} else {
				s.metrics.Key(ctx, ref.Declaration, op, outcome)
			}
		}
	}
	ref := refs[0]
	switch {
	case err == nil:
		record(memorystore.OutcomeOK)
		return nil
	case ctx.Err() != nil:
		record(memorystore.OutcomeCanceled)
		return fmt.Errorf("memory store %s: %s %s: %w", s.prefix, op, ref.Declaration, ctx.Err())
	case isConnectionError(err):
		record(memorystore.OutcomeUnavailable)
		s.watch.MarkDown(err)
		return fmt.Errorf("%w: %s %s: %s", memorystore.ErrUnavailable, op, ref.Declaration, memorystore.RedactError(err))
	case errors.Is(err, redis.ErrPoolTimeout):
		record(memorystore.OutcomeError)
		return fmt.Errorf("%w: %s %s: every connection of the pool is busy", memorystore.ErrUnavailable, op, ref.Declaration)
	}
	record(memorystore.OutcomeError)
	return fmt.Errorf("memory store %s: %s %s: %s", s.prefix, op, ref.Declaration, memorystore.RedactError(err))
}

// isConnectionError reports whether err comes from the connection rather
// than from a reply: an out-of-memory refusal, say, leaves the store up.
func isConnectionError(err error) bool {
	if errors.Is(err, redis.ErrPoolTimeout) {
		return false
	}
	if errors.Is(err, redis.ErrClosed) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var reply redis.Error
	return !errors.As(err, &reply)
}
