package instance

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"

	apiv1 "github.com/paperclipinc/karpenter-provider-hetzner/pkg/apis/v1"
)

// countingServerClient counts list and get requests, can fail lists, and can hold a
// list open until released, so tests can assert how many hcloud requests drift checks
// cost.
type countingServerClient struct {
	mu        sync.Mutex
	servers   map[int64]*hcloud.Server
	listCalls int
	getCalls  int
	listErr   error
	getErr    error
	// listGate and getGate, when set, block every list or get until closed.
	listGate chan struct{}
	getGate  chan struct{}
}

func newCountingServerClient(servers ...*hcloud.Server) *countingServerClient {
	c := &countingServerClient{servers: map[int64]*hcloud.Server{}}
	for _, s := range servers {
		c.servers[s.ID] = s
	}
	return c
}

func (c *countingServerClient) Create(context.Context, hcloud.ServerCreateOpts) (hcloud.ServerCreateResult, *hcloud.Response, error) {
	return hcloud.ServerCreateResult{}, nil, errors.New("not used")
}

func (c *countingServerClient) DeleteWithResult(context.Context, *hcloud.Server) (*hcloud.ServerDeleteResult, *hcloud.Response, error) {
	return nil, nil, errors.New("not used")
}

func (c *countingServerClient) GetByID(ctx context.Context, id int64) (*hcloud.Server, *hcloud.Response, error) {
	c.mu.Lock()
	c.getCalls++
	gate, err := c.getGate, c.getErr
	c.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.servers[id], nil, nil
}

func (c *countingServerClient) AllWithOpts(ctx context.Context, opts hcloud.ServerListOpts) ([]*hcloud.Server, error) {
	c.mu.Lock()
	c.listCalls++
	gate, err := c.listGate, c.listErr
	c.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*hcloud.Server, 0, len(c.servers))
	for _, s := range c.servers {
		if matchesSelector(s.Labels, opts.LabelSelector) {
			out = append(out, s)
		}
	}
	return out, nil
}

func (c *countingServerClient) counts() (list, get int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.listCalls, c.getCalls
}

func (c *countingServerClient) set(s *hcloud.Server) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.servers[s.ID] = s
}

func (c *countingServerClient) setListErr(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.listErr = err
}

func (c *countingServerClient) setGetErr(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.getErr = err
}

// waitForCounts blocks until at least list lists and get gets have started.
func (c *countingServerClient) waitForCounts(t *testing.T, list, get int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		l, g := c.counts()
		if l >= list && g >= get {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d lists and %d gets, have %d and %d", list, get, l, g)
		}
		time.Sleep(time.Millisecond)
	}
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeClock) Advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

func managedServer(id int64, networkID int64) *hcloud.Server {
	return &hcloud.Server{
		ID: id,
		Labels: map[string]string{
			apiv1.ServerLabelManagedBy: apiv1.ServerValueManagedBy,
			apiv1.ServerLabelCluster:   "test-cluster",
		},
		PrivateNet: []hcloud.ServerPrivateNet{{Network: &hcloud.Network{ID: networkID}}},
	}
}

func newSnapshotProvider(client ServerClient) (*Provider, *fakeClock) {
	clock := &fakeClock{now: time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)}
	p := NewProvider(client, "test-cluster")
	p.nowFn = clock.Now
	return p, clock
}

// The regression in #126: repeated drift checks across many nodes cost one list per
// TTL, not one GET per check.
func TestGetForDrift_RepeatedChecksAcrossNodesCostOneList(t *testing.T) {
	var servers []*hcloud.Server
	for id := int64(1); id <= 30; id++ {
		servers = append(servers, managedServer(id, 1))
	}
	client := newCountingServerClient(servers...)
	p, _ := newSnapshotProvider(client)

	for round := 0; round < 100; round++ {
		for id := int64(1); id <= 30; id++ {
			s, err := p.GetForDrift(context.Background(), FormatProviderID(id))
			if err != nil {
				t.Fatal(err)
			}
			if s == nil || s.ID != id {
				t.Fatalf("server %d: got %+v", id, s)
			}
		}
	}
	if list, get := client.counts(); list != 1 || get != 0 {
		t.Errorf("3000 drift checks on 30 nodes: want 1 list and 0 gets, got %d lists and %d gets", list, get)
	}
}

func TestGetForDrift_ConcurrentColdCacheSharesOneRefresh(t *testing.T) {
	client := newCountingServerClient(managedServer(1, 1), managedServer(2, 1))
	client.listGate = make(chan struct{})
	p, _ := newSnapshotProvider(client)

	const callers = 50
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s, err := p.GetForDrift(context.Background(), FormatProviderID(int64(i%2+1)))
			if err == nil && s == nil {
				err = errors.New("nil server")
			}
			errs <- err
		}(i)
	}
	// Let every caller reach the in-flight refresh before it completes.
	deadline := time.Now().Add(2 * time.Second)
	for {
		if list, _ := client.counts(); list >= 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	close(client.listGate)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if list, get := client.counts(); list != 1 || get != 0 {
		t.Errorf("want 1 list and 0 gets for %d concurrent cold callers, got %d lists and %d gets", callers, list, get)
	}
}

// A real change (here the network) is seen once the snapshot expires, and not before.
func TestGetForDrift_ExpiryPicksUpChanges(t *testing.T) {
	client := newCountingServerClient(managedServer(1, 1))
	p, clock := newSnapshotProvider(client)
	ctx := context.Background()

	if s, err := p.GetForDrift(ctx, FormatProviderID(1)); err != nil || s.PrivateNet[0].Network.ID != 1 {
		t.Fatalf("first read: %+v, %v", s, err)
	}
	client.set(managedServer(1, 2))

	clock.Advance(DefaultSnapshotTTL - time.Second)
	if s, _ := p.GetForDrift(ctx, FormatProviderID(1)); s.PrivateNet[0].Network.ID != 1 {
		t.Errorf("within the TTL the snapshot must be served, got network %d", s.PrivateNet[0].Network.ID)
	}
	clock.Advance(2 * time.Second)
	if s, _ := p.GetForDrift(ctx, FormatProviderID(1)); s.PrivateNet[0].Network.ID != 2 {
		t.Errorf("after the TTL the change must be seen, got network %d", s.PrivateNet[0].Network.ID)
	}
	if list, _ := client.counts(); list != 2 {
		t.Errorf("want 2 lists (initial + one expiry), got %d", list)
	}
}

// An ID the list does not hold (deleted, created after the refresh, or without this
// cluster's labels) costs one live lookup per refresh, not one per check.
func TestGetForDrift_MissingServerLookedUpOncePerRefresh(t *testing.T) {
	unlabelled := &hcloud.Server{ID: 7}
	client := newCountingServerClient(managedServer(1, 1), unlabelled)
	p, clock := newSnapshotProvider(client)
	ctx := context.Background()

	for i := 0; i < 20; i++ {
		if s, err := p.GetForDrift(ctx, FormatProviderID(7)); err != nil || s == nil || s.ID != 7 {
			t.Fatalf("unlabelled server: %+v, %v", s, err)
		}
		if s, err := p.GetForDrift(ctx, FormatProviderID(99)); err != nil || s != nil {
			t.Fatalf("missing server must be nil, got %+v, %v", s, err)
		}
	}
	if list, get := client.counts(); list != 1 || get != 2 {
		t.Errorf("want 1 list and 2 gets (one per missing ID), got %d lists and %d gets", list, get)
	}

	clock.Advance(DefaultSnapshotTTL)
	if _, err := p.GetForDrift(ctx, FormatProviderID(99)); err != nil {
		t.Fatal(err)
	}
	if list, get := client.counts(); list != 2 || get != 3 {
		t.Errorf("a refresh must forget memoized misses: want 2 lists and 3 gets, got %d and %d", list, get)
	}
}

// A failed refresh with no previous copy is an error, never an empty list, and the
// next attempt waits out a backoff instead of retrying on every call.
func TestGetForDrift_FailedColdRefreshBacksOff(t *testing.T) {
	client := newCountingServerClient(managedServer(1, 1))
	rateLimited := hcloud.Error{Code: hcloud.ErrorCodeRateLimitExceeded, Message: "limit reached"}
	client.setListErr(rateLimited)
	p, clock := newSnapshotProvider(client)
	ctx := context.Background()

	if _, err := p.GetForDrift(ctx, FormatProviderID(1)); !hcloud.IsError(err, hcloud.ErrorCodeRateLimitExceeded) {
		t.Fatalf("want the rate-limit error, got %v", err)
	}
	for i := 0; i < 100; i++ {
		if _, err := p.GetForDrift(ctx, FormatProviderID(1)); err == nil {
			t.Fatal("a failed refresh must not read as an empty, successful snapshot")
		}
	}
	if list, get := client.counts(); list != 1 || get != 0 {
		t.Errorf("during backoff no request may be made: want 1 list and 0 gets, got %d and %d", list, get)
	}

	client.setListErr(nil)
	clock.Advance(snapshotBackoffMin)
	if s, err := p.GetForDrift(ctx, FormatProviderID(1)); err != nil || s == nil {
		t.Fatalf("after the backoff the refresh must be retried: %+v, %v", s, err)
	}
	if list, _ := client.counts(); list != 2 {
		t.Errorf("want 2 lists, got %d", list)
	}
}

// A failed refresh keeps serving the previous copy, and consecutive failures back off
// longer each time.
func TestGetForDrift_FailedRefreshKeepsPreviousCopy(t *testing.T) {
	client := newCountingServerClient(managedServer(1, 1))
	p, clock := newSnapshotProvider(client)
	ctx := context.Background()

	if _, err := p.GetForDrift(ctx, FormatProviderID(1)); err != nil {
		t.Fatal(err)
	}
	client.setListErr(errors.New("503"))
	clock.Advance(DefaultSnapshotTTL)
	for i := 0; i < 10; i++ {
		s, err := p.GetForDrift(ctx, FormatProviderID(1))
		if err != nil || s == nil || s.ID != 1 {
			t.Fatalf("stale copy must be served after a failed refresh: %+v, %v", s, err)
		}
	}
	if list, get := client.counts(); list != 2 || get != 0 {
		t.Errorf("want 2 lists and 0 gets, got %d and %d", list, get)
	}

	clock.Advance(snapshotBackoffMin) // first backoff over: retry, fail again
	_, _ = p.GetForDrift(ctx, FormatProviderID(1))
	clock.Advance(snapshotBackoffMin) // second backoff is twice as long: no request
	_, _ = p.GetForDrift(ctx, FormatProviderID(1))
	if list, _ := client.counts(); list != 3 {
		t.Errorf("second backoff must double: want 3 lists, got %d", list)
	}
	clock.Advance(snapshotBackoffMin)
	_, _ = p.GetForDrift(ctx, FormatProviderID(1))
	if list, _ := client.counts(); list != 4 {
		t.Errorf("want a retry after the doubled backoff: 4 lists, got %d", list)
	}
}

// The caller that starts a refresh may give up; the refresh still completes for the
// others.
func TestGetForDrift_CancelledFirstCallerDoesNotCancelRefresh(t *testing.T) {
	client := newCountingServerClient(managedServer(1, 1))
	client.listGate = make(chan struct{})
	p, _ := newSnapshotProvider(client)

	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() {
		_, err := p.GetForDrift(ctx, FormatProviderID(1))
		first <- err
	}()
	for {
		if list, _ := client.counts(); list == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	second := make(chan error, 1)
	go func() {
		_, err := p.GetForDrift(context.Background(), FormatProviderID(1))
		second <- err
	}()
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("first caller: want context.Canceled, got %v", err)
	}
	close(client.listGate)
	if err := <-second; err != nil {
		t.Fatalf("second caller must get the refresh result, got %v", err)
	}
	if list, _ := client.counts(); list != 1 {
		t.Errorf("want 1 list, got %d", list)
	}
}

func TestGetForDrift_InvalidProviderID(t *testing.T) {
	p, _ := newSnapshotProvider(newCountingServerClient())
	if _, err := p.GetForDrift(context.Background(), "aws:///i-123"); err == nil {
		t.Fatal("want a parse error")
	}
}

// A failed live lookup of an ID missing from the list backs off like a failed refresh,
// keeps returning its error meanwhile, and recovers after the retry time (#127 review).
func TestGetForDrift_FailedLookupBacksOff(t *testing.T) {
	client := newCountingServerClient(managedServer(1, 1))
	rateLimited := hcloud.Error{Code: hcloud.ErrorCodeRateLimitExceeded, Message: "limit reached"}
	client.setGetErr(rateLimited)
	p, clock := newSnapshotProvider(client)
	ctx := context.Background()

	for i := 0; i < 100; i++ {
		if _, err := p.GetForDrift(ctx, FormatProviderID(99)); !hcloud.IsError(err, hcloud.ErrorCodeRateLimitExceeded) {
			t.Fatalf("call %d: want the rate-limit error, got %v", i, err)
		}
	}
	if list, get := client.counts(); list != 1 || get != 1 {
		t.Fatalf("100 failed lookups of one ID within the backoff: want 1 list and 1 get, got %d and %d", list, get)
	}

	clock.Advance(snapshotBackoffMin) // first backoff over: retry, fail again
	_, _ = p.GetForDrift(ctx, FormatProviderID(99))
	clock.Advance(snapshotBackoffMin) // the second backoff is twice as long: no request
	_, _ = p.GetForDrift(ctx, FormatProviderID(99))
	if _, get := client.counts(); get != 2 {
		t.Fatalf("second lookup backoff must double: want 2 gets, got %d", get)
	}

	// Backoff keeps doubling: 10 s, then 20 s, then 40 s, the last one past the
	// refresh at one minute.
	clock.Advance(snapshotBackoffMin) // t=15s: retry, fail
	_, _ = p.GetForDrift(ctx, FormatProviderID(99))
	clock.Advance(4 * snapshotBackoffMin) // t=35s: retry, fail; next retry at t=75s
	_, _ = p.GetForDrift(ctx, FormatProviderID(99))
	if _, get := client.counts(); get != 4 {
		t.Fatalf("want 4 gets after four backoff steps, got %d", get)
	}

	// A refresh in between does not reset the lookup's backoff.
	clock.Advance(DefaultSnapshotTTL - 7*snapshotBackoffMin) // t=60s
	if _, err := p.GetForDrift(ctx, FormatProviderID(99)); !hcloud.IsError(err, hcloud.ErrorCodeRateLimitExceeded) {
		t.Fatalf("after a refresh the lookup must still back off, got %v", err)
	}
	if list, get := client.counts(); list != 2 || get != 4 {
		t.Fatalf("want 2 lists and still 4 gets, got %d and %d", list, get)
	}

	client.setGetErr(nil)
	clock.Advance(3 * snapshotBackoffMin) // t=75s
	for i := 0; i < 10; i++ {
		if s, err := p.GetForDrift(ctx, FormatProviderID(99)); err != nil || s != nil {
			t.Fatalf("after the backoff the lookup must recover to not-found: %+v, %v", s, err)
		}
	}
	if _, get := client.counts(); get != 5 {
		t.Errorf("a recovered lookup is reused until the next refresh: want 5 gets, got %d", get)
	}
}

// Concurrent checks of one missing ID share a single GET, and a waiter that gives up
// does not cancel it for the others (#127 review).
func TestGetForDrift_ConcurrentMissingLookupsShareOneGet(t *testing.T) {
	unlabelled := &hcloud.Server{ID: 7}
	client := newCountingServerClient(managedServer(1, 1), unlabelled)
	p, _ := newSnapshotProvider(client)
	if _, err := p.GetForDrift(context.Background(), FormatProviderID(1)); err != nil {
		t.Fatal(err)
	}
	client.getGate = make(chan struct{})

	cctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() {
		_, err := p.GetForDrift(cctx, FormatProviderID(7))
		first <- err
	}()
	client.waitForCounts(t, 1, 1)

	const callers = 50
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := p.GetForDrift(context.Background(), FormatProviderID(7))
			if err == nil && (s == nil || s.ID != 7) {
				err = errors.New("wrong server")
			}
			errs <- err
		}()
	}
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter: want context.Canceled, got %v", err)
	}
	time.Sleep(20 * time.Millisecond) // let the other callers join the lookup
	close(client.getGate)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if list, get := client.counts(); list != 1 || get != 1 {
		t.Errorf("want 1 list and 1 get for %d concurrent lookups of one ID, got %d and %d", callers+1, list, get)
	}
}

// While refreshes keep failing, the previous copy is served only up to snapshotMaxAge;
// beyond it checks return the refresh error, and the first good refresh recovers
// (#127 review).
func TestGetForDrift_StaleCopyHasMaximumAge(t *testing.T) {
	client := newCountingServerClient(managedServer(1, 1))
	p, clock := newSnapshotProvider(client)
	ctx := context.Background()
	if _, err := p.GetForDrift(ctx, FormatProviderID(1)); err != nil {
		t.Fatal(err)
	}

	outage := errors.New("503")
	client.setListErr(outage)
	start := clock.Now()
	for clock.Now().Sub(start) < snapshotMaxAge-time.Second {
		clock.Advance(time.Second)
		if s, err := p.GetForDrift(ctx, FormatProviderID(1)); err != nil || s == nil {
			t.Fatalf("copy %s old must still be served: %+v, %v", clock.Now().Sub(start), s, err)
		}
	}
	clock.Advance(time.Second)
	for i := 0; i < 10; i++ {
		if s, err := p.GetForDrift(ctx, FormatProviderID(1)); !errors.Is(err, outage) || s != nil {
			t.Fatalf("copy at the maximum age must not be served: %+v, %v", s, err)
		}
	}
	clock.Advance(24 * time.Hour)
	if _, err := p.GetForDrift(ctx, FormatProviderID(1)); !errors.Is(err, outage) {
		t.Fatalf("a day-old copy must not be served, got %v", err)
	}
	// Backoff still bounds the requests: about one list per backoff step, not per check.
	if list, _ := client.counts(); list > 12 {
		t.Errorf("failed refreshes must back off: want at most 12 lists, got %d", list)
	}

	client.setListErr(nil)
	client.set(managedServer(1, 2))
	clock.Advance(snapshotBackoffMax)
	s, err := p.GetForDrift(ctx, FormatProviderID(1))
	if err != nil || s == nil || s.PrivateNet[0].Network.ID != 2 {
		t.Fatalf("the first good refresh must recover with current data: %+v, %v", s, err)
	}
}

// A successful refresh after a failed lookup's retry time has passed must not reset the
// lookup's failure streak (#127 review): with failed GETs at 0, 5, 15, 35 and 75 s and
// the refresh at 75 s, the fifth failure backs off for 80 s, not 5 s.
func TestGetForDrift_RefreshAfterRetryDeadlineKeepsFailureStreak(t *testing.T) {
	client := newCountingServerClient(managedServer(1, 1))
	client.setGetErr(errors.New("503"))
	p, clock := newSnapshotProvider(client)
	ctx := context.Background()

	for _, step := range []time.Duration{0, 5, 10, 20, 40} { // t = 0, 5, 15, 35, 75 s
		clock.Advance(step * time.Second)
		_, _ = p.GetForDrift(ctx, FormatProviderID(99))
	}
	if list, get := client.counts(); list != 2 || get != 5 {
		t.Fatalf("want 2 lists (t=0, t=75s) and 5 gets, got %d and %d", list, get)
	}

	clock.Advance(snapshotBackoffMin) // t=80s: a reset streak would retry here
	_, _ = p.GetForDrift(ctx, FormatProviderID(99))
	clock.Advance(74 * time.Second) // t=154s: refresh, still inside the 80 s backoff
	_, _ = p.GetForDrift(ctx, FormatProviderID(99))
	if list, get := client.counts(); list != 3 || get != 5 {
		t.Fatalf("the fifth consecutive failure must back off 80 s across refreshes: want 3 lists and 5 gets, got %d and %d", list, get)
	}
	clock.Advance(time.Second) // t=155s: backoff over
	_, _ = p.GetForDrift(ctx, FormatProviderID(99))
	if _, get := client.counts(); get != 6 {
		t.Fatalf("after 80 s the lookup must retry: want 6 gets, got %d", get)
	}

	client.setGetErr(nil)
	clock.Advance(snapshotBackoffMax)
	if s, err := p.GetForDrift(ctx, FormatProviderID(99)); err != nil || s != nil {
		t.Fatalf("recovered lookup: want not-found, got %+v, %v", s, err)
	}
	client.setGetErr(errors.New("503"))
	clock.Advance(DefaultSnapshotTTL)
	_, _ = p.GetForDrift(ctx, FormatProviderID(99))
	clock.Advance(snapshotBackoffMin)
	_, _ = p.GetForDrift(ctx, FormatProviderID(99))
	if _, get := client.counts(); get != 9 {
		t.Fatalf("a recovered lookup starts a new streak with the minimum backoff: want 9 gets, got %d", get)
	}
}

// A GET still in flight when the list refreshes keeps its failure and backoff, and
// checks during the refresh join it rather than starting a second GET (#127 review).
func TestGetForDrift_LookupInFlightAcrossRefreshKeepsBackoff(t *testing.T) {
	client := newCountingServerClient(managedServer(1, 1))
	p, clock := newSnapshotProvider(client)
	ctx := context.Background()
	if _, err := p.GetForDrift(ctx, FormatProviderID(1)); err != nil { // t=0: prime the list
		t.Fatal(err)
	}

	client.setGetErr(errors.New("503"))
	client.getGate = make(chan struct{})
	clock.Advance(59 * time.Second)
	results := make(chan error, 2)
	lookup := func() {
		_, err := p.GetForDrift(ctx, FormatProviderID(99))
		results <- err
	}
	go lookup()
	client.waitForCounts(t, 1, 1)

	clock.Advance(time.Second) // t=60s: another drift check refreshes the list
	if _, err := p.GetForDrift(ctx, FormatProviderID(1)); err != nil {
		t.Fatal(err)
	}
	go lookup()
	time.Sleep(20 * time.Millisecond) // let the second check join the GET in flight
	close(client.getGate)
	for i := 0; i < 2; i++ {
		if err := <-results; err == nil {
			t.Fatalf("waiter %d: want the GET error", i)
		}
	}

	_, _ = p.GetForDrift(ctx, FormatProviderID(99))
	if list, get := client.counts(); list != 2 || get != 1 {
		t.Fatalf("a GET failing across a refresh must still back off: want 2 lists and 1 get, got %d and %d", list, get)
	}
}

func lookupFailureCount(p *Provider) int {
	p.snapshot.mu.Lock()
	defer p.snapshot.mu.Unlock()
	return len(p.snapshot.lookupFailures)
}

// A failure record for an ID nobody checks any more (its NodeClaim is gone) is dropped
// once it has been idle for lookupFailureIdle, and the ID recovers normally if it is
// checked again (#131).
func TestGetForDrift_RetiredLookupFailureExpires(t *testing.T) {
	client := newCountingServerClient(managedServer(1, 1))
	client.setGetErr(errors.New("503"))
	p, clock := newSnapshotProvider(client)
	ctx := context.Background()
	if _, err := p.GetForDrift(ctx, FormatProviderID(99)); err == nil {
		t.Fatal("want the GET error")
	}

	// Only other nodes are checked from now on; each check past the TTL refreshes.
	start := clock.Now()
	for clock.Now().Sub(start) < lookupFailureIdle-DefaultSnapshotTTL {
		clock.Advance(DefaultSnapshotTTL)
		if _, err := p.GetForDrift(ctx, FormatProviderID(1)); err != nil {
			t.Fatal(err)
		}
		if n := lookupFailureCount(p); n != 1 {
			t.Fatalf("a failure idle for %s must be kept, %d records", clock.Now().Sub(start), n)
		}
	}
	clock.Advance(2 * DefaultSnapshotTTL)
	if _, err := p.GetForDrift(ctx, FormatProviderID(1)); err != nil {
		t.Fatal(err)
	}
	if n := lookupFailureCount(p); n != 0 {
		t.Fatalf("a retired ID's failure must expire after %s idle, %d records left", lookupFailureIdle, n)
	}

	client.setGetErr(nil)
	_, before := client.counts()
	if s, err := p.GetForDrift(ctx, FormatProviderID(99)); err != nil || s != nil {
		t.Fatalf("an expired ID checked again must look up live: %+v, %v", s, err)
	}
	if _, get := client.counts(); get != before+1 {
		t.Fatalf("want one live GET for the returning ID, got %d", get-before)
	}
}

// An ID that keeps failing and keeps being checked never loses its failure streak,
// however long it fails (#131 must not undo the #127 review fix). It is checked at
// core's slowest retry cadence for a failed drift check (controller-runtime's default
// per-item backoff cap), with only the snapshot refreshes of other nodes in between.
func TestGetForDrift_ActiveFailingLookupKeepsStreakPastIdle(t *testing.T) {
	client := newCountingServerClient(managedServer(1, 1))
	client.setGetErr(errors.New("503"))
	p, clock := newSnapshotProvider(client)
	ctx := context.Background()

	const coreRetryCap = 1000 * time.Second
	for elapsed := time.Duration(0); elapsed < 8*lookupFailureIdle; elapsed += coreRetryCap {
		_, _ = p.GetForDrift(ctx, FormatProviderID(99))
		for step := time.Duration(0); step < coreRetryCap; step += DefaultSnapshotTTL {
			clock.Advance(DefaultSnapshotTTL)
			_, _ = p.GetForDrift(ctx, FormatProviderID(1))
		}
	}
	_, get := client.counts()
	p.snapshot.mu.Lock()
	f, ok := p.snapshot.lookupFailures[99]
	p.snapshot.mu.Unlock()
	if !ok || f.count != get {
		t.Fatalf("the streak of an ID checked every 1000 s must survive: record %+v (present %v), %d gets", f, ok, get)
	}
	if want := int(8 * lookupFailureIdle / coreRetryCap); get < want {
		t.Fatalf("each check after the deadline must retry: want at least %d gets, got %d", want, get)
	}
}

// Under steady churn, where IDs fail once and are never checked again, the retained
// failure records stay bounded by the churn rate, not by uptime (#131).
func TestGetForDrift_LookupFailuresBoundedUnderChurn(t *testing.T) {
	client := newCountingServerClient(managedServer(1, 1))
	client.setGetErr(errors.New("503"))
	p, clock := newSnapshotProvider(client)
	ctx := context.Background()

	const perMinute = 10
	maxRetained, next := 0, int64(1000)
	for minute := 0; minute < 24*60; minute++ {
		for i := 0; i < perMinute; i++ {
			_, _ = p.GetForDrift(ctx, FormatProviderID(next))
			next++
		}
		if n := lookupFailureCount(p); n > maxRetained {
			maxRetained = n
		}
		clock.Advance(time.Minute)
	}
	bound := perMinute * int((lookupFailureIdle+DefaultSnapshotTTL)/time.Minute+1)
	t.Logf("max retained failure records over 24h at %d new failing IDs/min: %d (bound %d)", perMinute, maxRetained, bound)
	if maxRetained > bound {
		t.Fatalf("retained failure records must stay bounded: max %d, bound %d", maxRetained, bound)
	}
}
