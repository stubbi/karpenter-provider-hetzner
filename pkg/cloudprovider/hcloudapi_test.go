package cloudprovider_test

// The re-sent POST of #146 with the real hcloud-go client (its retry policy and
// action waiter included) against an httptest fake of the parts of the hcloud
// API the provider uses. Nothing here reaches api.hetzner.cloud.
//
// Whether hcloud checks stock before or after the server name is not known; the
// fake can do either, and the test covers both.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/hetznercloud/hcloud-go/v2/hcloud/schema"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	karpcp "sigs.k8s.io/karpenter/pkg/cloudprovider"

	apiv1 "github.com/paperclipinc/karpenter-provider-hetzner/pkg/apis/v1"
	"github.com/paperclipinc/karpenter-provider-hetzner/pkg/cloudprovider"
	"github.com/paperclipinc/karpenter-provider-hetzner/pkg/providers/imagefamily"
	"github.com/paperclipinc/karpenter-provider-hetzner/pkg/providers/instance"
	"github.com/paperclipinc/karpenter-provider-hetzner/pkg/providers/instancetype"
)

type fakeHCloudAPI struct {
	srv *httptest.Server

	mu          sync.Mutex
	serverTypes []*hcloud.ServerType
	servers     map[int64]*hcloud.Server
	nextID      int64
	actions     map[int64]*hcloud.Action

	// loseCreateResponses successful creates hold their response past the
	// client timeout, so hcloud-go re-sends the POST.
	loseCreateResponses int
	// stockBeforeName makes POST /servers check stock before the name.
	stockBeforeName bool
	// lastSlot makes every create take the last slot of its offering.
	lastSlot   bool
	outOfStock map[string]bool
	// hideNew keeps servers out of lists, as a List that has not caught up.
	hideNew bool
	hidden  map[int64]bool

	posts, creates int
}

func newFakeHCloudAPI(t *testing.T, types []*hcloud.ServerType) *fakeHCloudAPI {
	f := &fakeHCloudAPI{serverTypes: types, servers: map[int64]*hcloud.Server{}, nextID: 100,
		actions: map[int64]*hcloud.Action{}, outOfStock: map[string]bool{}, hidden: map[int64]bool{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /server_types", f.listServerTypes)
	mux.HandleFunc("GET /servers", f.listServers)
	mux.HandleFunc("POST /servers", f.createServer)
	mux.HandleFunc("GET /servers/{id}", f.getServer)
	mux.HandleFunc("GET /actions", f.listActions)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// client is an hcloud client with the provider's retry policy and a short
// timeout, so a lost response costs milliseconds.
func (f *fakeHCloudAPI) client(timeout time.Duration) *hcloud.Client {
	return hcloud.NewClient(
		hcloud.WithEndpoint(f.srv.URL),
		hcloud.WithToken("fake-token-for-tests"),
		hcloud.WithHTTPClient(&http.Client{Timeout: timeout}),
		hcloud.WithRetryOpts(hcloud.RetryOpts{BackoffFunc: hcloud.ConstantBackoff(10 * time.Millisecond), MaxRetries: 5}),
		hcloud.WithPollOpts(hcloud.PollOpts{BackoffFunc: hcloud.ConstantBackoff(10 * time.Millisecond)}),
	)
}

func writeAPIJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeAPIError(w http.ResponseWriter, status int, code hcloud.ErrorCode, msg string) {
	writeAPIJSON(w, status, schema.ErrorResponse{Error: schema.Error{Code: string(code), Message: msg}})
}

func (f *fakeHCloudAPI) listServerTypes(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := schema.ServerTypeListResponse{}
	for _, st := range f.serverTypes {
		out.ServerTypes = append(out.ServerTypes, hcloud.SchemaFromServerType(st))
	}
	writeAPIJSON(w, http.StatusOK, out)
}

func (f *fakeHCloudAPI) listServers(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := schema.ServerListResponse{Servers: []schema.Server{}}
	for id := int64(100); id < f.nextID; id++ {
		s, ok := f.servers[id]
		if ok && !f.hidden[id] && matchesLabelSelector(s.Labels, r.URL.Query().Get("label_selector")) {
			out.Servers = append(out.Servers, hcloud.SchemaFromServer(s))
		}
	}
	writeAPIJSON(w, http.StatusOK, out)
}

func (f *fakeHCloudAPI) createServer(w http.ResponseWriter, r *http.Request) {
	var req schema.ServerCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, hcloud.ErrorCodeInvalidInput, err.Error())
		return
	}
	stName := req.ServerType.Name
	f.mu.Lock()
	f.posts++
	offering := stName + "/" + req.Location
	nameTaken := false
	for _, s := range f.servers {
		nameTaken = nameTaken || s.Name == req.Name
	}
	switch {
	case f.outOfStock[offering] && (f.stockBeforeName || !nameTaken):
		f.mu.Unlock()
		writeAPIError(w, http.StatusPreconditionFailed, hcloud.ErrorCodeResourceUnavailable, "server type "+stName+" unavailable in "+req.Location)
		return
	case nameTaken:
		f.mu.Unlock()
		writeAPIError(w, http.StatusConflict, hcloud.ErrorCodeUniquenessError, "server name is already used")
		return
	}
	id := f.nextID
	f.nextID++
	f.creates++
	var st *hcloud.ServerType
	for _, x := range f.serverTypes {
		if x.Name == stName {
			st = x
		}
	}
	labels := map[string]string{}
	if req.Labels != nil {
		for k, v := range *req.Labels {
			labels[k] = v
		}
	}
	s := &hcloud.Server{ID: id, Name: req.Name, Status: hcloud.ServerStatusRunning, Created: time.Now(),
		ServerType: st, Location: &hcloud.Location{Name: req.Location}, Labels: labels,
		Image: &hcloud.Image{ID: 42, Type: hcloud.ImageTypeSystem, Architecture: hcloud.ArchitectureX86}}
	f.servers[id] = s
	f.hidden[id] = f.hideNew
	if f.lastSlot {
		f.outOfStock[offering] = true
	}
	action := &hcloud.Action{ID: id, Command: "create_server", Status: hcloud.ActionStatusSuccess, Started: time.Now(),
		Resources: []*hcloud.ActionResource{{ID: id, Type: hcloud.ActionResourceTypeServer}}}
	f.actions[action.ID] = action
	resp := schema.ServerCreateResponse{Server: hcloud.SchemaFromServer(s), Action: hcloud.SchemaFromAction(action),
		NextActions: []schema.Action{}}
	lose := f.loseCreateResponses > 0
	if lose {
		f.loseCreateResponses--
	}
	f.mu.Unlock()
	if lose {
		// hcloud carried the request out; the caller never hears back.
		<-r.Context().Done()
		return
	}
	writeAPIJSON(w, http.StatusCreated, resp)
}

func (f *fakeHCloudAPI) getServer(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.servers[id]
	if !ok {
		writeAPIError(w, http.StatusNotFound, hcloud.ErrorCodeNotFound, "server not found")
		return
	}
	writeAPIJSON(w, http.StatusOK, schema.ServerGetResponse{Server: hcloud.SchemaFromServer(s)})
}

func (f *fakeHCloudAPI) listActions(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := schema.ActionListResponse{Actions: []schema.Action{}}
	for _, v := range r.URL.Query()["id"] {
		id, _ := strconv.ParseInt(v, 10, 64)
		if a, ok := f.actions[id]; ok {
			out.Actions = append(out.Actions, hcloud.SchemaFromAction(a))
		}
	}
	writeAPIJSON(w, http.StatusOK, out)
}

// A create whose response is lost: hcloud-go re-sends the POST after the client
// timeout, and the first copy's server took the offering's last slot. If hcloud
// checks the name first, the copy gets uniqueness_error; if it checks stock
// first, resource_unavailable. Either way Create must return the server the first
// copy created, described by itself, unless List does not show it yet: then the
// capacity error stands and the orphan sweep is the backstop.
func TestHCloudAPI_ResentPostAfterLostResponse(t *testing.T) {
	for name, tc := range map[string]struct {
		stockBeforeName, listLags, wantAdopted bool
	}{
		"name checked first":                 {wantAdopted: true},
		"stock checked first":                {stockBeforeName: true, wantAdopted: true},
		"stock checked first, the list lags": {stockBeforeName: true, listLags: true},
	} {
		t.Run(name, func(t *testing.T) {
			api := newFakeHCloudAPI(t, adoptTypes())
			api.loseCreateResponses, api.lastSlot = 1, true
			api.stockBeforeName, api.hideNew = tc.stockBeforeName, tc.listLags
			hc := api.client(300 * time.Millisecond)
			_ = apiv1.SchemeBuilder.AddToScheme(scheme.Scheme)
			kube := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(adoptNodeClass()).Build()
			cp := cloudprovider.NewCloudProvider(kube,
				instance.NewProviderWithWaiter(&hc.Server, "test-cluster", &hc.Action),
				instancetype.NewProvider(&hc.ServerType), imagefamily.NewProvider(&hc.Image))

			created, err := cp.Create(context.Background(), createNodeClaim())

			api.mu.Lock()
			posts, creates, servers := api.posts, api.creates, len(api.servers)
			var s *hcloud.Server
			for _, x := range api.servers {
				s = x
			}
			api.mu.Unlock()
			if posts != 2 || creates != 1 || servers != 1 {
				t.Fatalf("%d POSTs, %d creates, %d servers; want the POST re-sent once and one server", posts, creates, servers)
			}
			if !tc.wantAdopted {
				if !karpcp.IsInsufficientCapacityError(err) {
					t.Fatalf("Create = %v, want the capacity error to stand while List does not show the server", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Create = %v, want server %d", err, s.ID)
			}
			if created.Status.ProviderID != instance.FormatProviderID(s.ID) {
				t.Errorf("provider ID %s, want server %d", created.Status.ProviderID, s.ID)
			}
			wantDescribes(t, created, s.ServerType.Name, s.Location.Name)
			if created.Annotations[apiv1.AnnotationNodeClassHash] != adoptNodeClass().Hash() {
				t.Errorf("hash %s, want %s", created.Annotations[apiv1.AnnotationNodeClassHash], adoptNodeClass().Hash())
			}
		})
	}
}
