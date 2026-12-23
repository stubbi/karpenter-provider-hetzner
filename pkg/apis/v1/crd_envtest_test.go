package v1_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	apiv1 "github.com/paperclipinc/karpenter-provider-hetzner/pkg/apis/v1"
)

const shippedCRDPath = "../../../charts/karpenter-provider-hetzner/crds/karpenter.hetzner.cloud_hcloudnodeclasses.yaml"

// TestCRD_KubeletAdmission installs the shipped CRD on a real API server and
// checks spec.kubelet admission end to end: the schema must compile and fit the
// CEL cost budget, and the key rules must admit every kubelet signal while
// refusing anything else. Needs envtest binaries; run via make test-envtest.
func TestCRD_KubeletAdmission(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; run make test-envtest")
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{"../../../charts/karpenter-provider-hetzner/crds"},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("installing the CRDs: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	c, err := client.New(cfg, client.Options{})
	if err != nil {
		t.Fatal(err)
	}

	n := 0
	createSpec := func(extra map[string]any) error {
		n++
		spec := map[string]any{
			"locations":     []any{"nbg1"},
			"networkID":     int64(1),
			"imageSelector": map[string]any{"family": "ubuntu"},
		}
		for k, v := range extra {
			spec[k] = v
		}
		return c.Create(context.Background(), &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "karpenter.hetzner.cloud/v1",
			"kind":       "HCloudNodeClass",
			"metadata":   map[string]any{"name": fmt.Sprintf("nc-%d", n)},
			"spec":       spec,
		}})
	}
	create := func(kubelet map[string]any) error {
		return createSpec(map[string]any{"kubelet": kubelet})
	}

	allSignals := map[string]any{}
	for _, s := range []string{"memory.available", "allocatableMemory.available", "nodefs.available", "nodefs.inodesFree",
		"imagefs.available", "imagefs.inodesFree", "containerfs.available", "containerfs.inodesFree", "pid.available"} {
		allSignals[s] = "10%"
	}
	for name, tc := range map[string]struct {
		kubelet map[string]any
		admit   bool
	}{
		"every kubelet eviction signal": {map[string]any{"evictionHard": allSignals}, true},
		"every reservation key": {map[string]any{
			"systemReserved": map[string]any{"cpu": "200m", "memory": "512Mi", "ephemeral-storage": "1Gi", "pid": "100"},
			"kubeReserved":   map[string]any{"cpu": "200m", "memory": "512Mi", "ephemeral-storage": "1Gi", "pid": "100"},
		}, true},
		"unknown eviction signal":  {map[string]any{"evictionHard": map[string]any{"memory.free": "1Gi"}}, false},
		"unknown reservation key":  {map[string]any{"kubeReserved": map[string]any{"gpu": "1"}}, false},
		"kubelet flag syntax":      {map[string]any{"evictionHard": map[string]any{"memory.available": "<400Mi"}}, false},
		"non-quantity reservation": {map[string]any{"systemReserved": map[string]any{"memory": "512MB"}}, false},
		"maxPods in range":         {map[string]any{"maxPods": int64(250)}, true},
		"maxPods zero":             {map[string]any{"maxPods": int64(0)}, false},
		"maxPods too large":        {map[string]any{"maxPods": int64(5000)}, false},
	} {
		t.Run(name, func(t *testing.T) {
			if err := create(tc.kubelet); (err == nil) != tc.admit {
				t.Errorf("admitted=%v, want %v (err: %v)", err == nil, tc.admit, err)
			}
		})
	}

	for value, admit := range map[string]bool{"7": true, "6.5": true, "50": false, "7%": false} {
		t.Run("vmMemoryOverheadPercent "+value, func(t *testing.T) {
			if err := createSpec(map[string]any{"vmMemoryOverheadPercent": value}); (err == nil) != admit {
				t.Errorf("admitted=%v, want %v (err: %v)", err == nil, admit, err)
			}
		})
	}
}

// TestCRD_PlacementGroupAdmission checks spec.placementGroupIDs admission on a
// real API server: positive IDs only, no duplicates, and never together with
// placementGroupStrategy none, which would otherwise silently ignore one of them.
func TestCRD_PlacementGroupAdmission(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; run make test-envtest")
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{"../../../charts/karpenter-provider-hetzner/crds"},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("installing the CRDs: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	c, err := client.New(cfg, client.Options{})
	if err != nil {
		t.Fatal(err)
	}

	n := 0
	for name, tc := range map[string]struct {
		spec  map[string]any
		admit bool
	}{
		"ids with default strategy": {map[string]any{"placementGroupIDs": []any{int64(1), int64(2)}}, true},
		"ids with spread":           {map[string]any{"placementGroupIDs": []any{int64(1)}, "placementGroupStrategy": "spread"}, true},
		"ids with none":             {map[string]any{"placementGroupIDs": []any{int64(1)}, "placementGroupStrategy": "none"}, false},
		"zero id":                   {map[string]any{"placementGroupIDs": []any{int64(0)}}, false},
		"duplicate ids":             {map[string]any{"placementGroupIDs": []any{int64(3), int64(3)}}, false},
		"empty list":                {map[string]any{"placementGroupIDs": []any{}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			n++
			spec := map[string]any{
				"locations":     []any{"nbg1"},
				"networkID":     int64(1),
				"imageSelector": map[string]any{"family": "ubuntu"},
			}
			for k, v := range tc.spec {
				spec[k] = v
			}
			err := c.Create(context.Background(), &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "karpenter.hetzner.cloud/v1",
				"kind":       "HCloudNodeClass",
				"metadata":   map[string]any{"name": fmt.Sprintf("pg-%d", n)},
				"spec":       spec,
			}})
			if (err == nil) != tc.admit {
				t.Errorf("admitted=%v, want %v (err: %v)", err == nil, tc.admit, err)
			}
		})
	}
}

// TestCRD_LabelsAdmission checks that spec.labels refuses the server labels the
// provider sets itself, on create and when an update adds one, and admits every
// other key, including other karpenter.sh/ keys (#147).
func TestCRD_LabelsAdmission(t *testing.T) {
	c := startCRDEnv(t, nil)
	for _, key := range apiv1.ProviderServerLabels {
		t.Run("create with "+key, func(t *testing.T) {
			err := c.Create(context.Background(), nodeClassWithLabels("create-"+labelSuffix(key), map[string]any{key: "batch"}))
			if err == nil || !strings.Contains(err.Error(), "labels must not set the keys the provider sets") {
				t.Errorf("admitted (err: %v), want the provider-key message", err)
			}
		})
	}
	for name, labels := range map[string]map[string]any{
		"ordinary keys":              {"env": "prod", "team": "data"},
		"another karpenter.sh key":   {"karpenter.sh/team": "data"},
		"a prefix of a provider key": {"karpenter.sh/node": "x"},
	} {
		t.Run("create with "+name, func(t *testing.T) {
			if err := c.Create(context.Background(), nodeClassWithLabels("ok-"+labelSuffix(name), labels)); err != nil {
				t.Errorf("refused: %v", err)
			}
		})
	}

	t.Run("update adding a provider key", func(t *testing.T) {
		obj := nodeClassWithLabels("update-add", map[string]any{"env": "prod"})
		if err := c.Create(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
		_ = unstructured.SetNestedField(obj.Object, "batch", "spec", "labels", apiv1.ServerLabelNodePool)
		if err := c.Update(context.Background(), obj); err == nil {
			t.Error("admitted an update adding karpenter.sh/nodepool")
		}
	})
}

// TestCRD_LabelsExistingProviderKey covers a NodeClass admitted before the rule
// existed, by installing the shipped CRD without it, creating the object, then
// upgrading the CRD in place as the README tells operators to. Kubernetes
// ratchets CRD validation (1.30+), so the object keeps working: metadata and
// status writes, which the provider's own controllers make, and spec edits that
// leave spec.labels alone are admitted. Changing spec.labels while it still
// names a provider key is refused, and removing the key is the way out (#147).
func TestCRD_LabelsExistingProviderKey(t *testing.T) {
	var labelsRule apiextensionsv1.ValidationRules
	c := startCRDEnv(t, func(crd *apiextensionsv1.CustomResourceDefinition) {
		props := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties
		labels := props["labels"]
		labelsRule, labels.XValidations = labels.XValidations, nil
		props["labels"] = labels
	})
	if len(labelsRule) != 1 {
		t.Fatalf("spec.labels has %d validation rules in the shipped CRD, want 1", len(labelsRule))
	}
	ctx := context.Background()

	existing := nodeClassWithLabels("existing", map[string]any{apiv1.ServerLabelNodePool: "batch", "env": "prod"})
	if err := c.Create(ctx, existing); err != nil {
		t.Fatalf("creating the NodeClass under the old CRD: %v", err)
	}

	// Upgrade the CRD to the shipped one and wait until the API server enforces it.
	shipped := readShippedCRD(t)
	current := &apiextensionsv1.CustomResourceDefinition{}
	if err := c.Get(ctx, client.ObjectKey{Name: shipped.Name}, current); err != nil {
		t.Fatal(err)
	}
	current.Spec = shipped.Spec
	if err := c.Update(ctx, current); err != nil {
		t.Fatalf("upgrading the CRD: %v", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for i := 0; ; i++ {
		probe := nodeClassWithLabels(fmt.Sprintf("probe-%d", i), map[string]any{apiv1.ServerLabelNodePool: "batch"})
		err := c.Create(ctx, probe)
		if err != nil {
			break
		}
		_ = c.Delete(ctx, probe)
		if time.Now().After(deadline) {
			t.Fatal("the upgraded CRD still admits karpenter.sh/nodepool in spec.labels after 30s")
		}
		time.Sleep(100 * time.Millisecond)
	}

	get := func(t *testing.T) *unstructured.Unstructured {
		t.Helper()
		obj := nodeClassWithLabels("existing", nil)
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			t.Fatal(err)
		}
		return obj
	}
	t.Run("annotation write", func(t *testing.T) {
		obj := get(t)
		obj.SetAnnotations(map[string]string{apiv1.AnnotationNodeClassHash: "0123456789abcdef"})
		if err := c.Update(ctx, obj); err != nil {
			t.Errorf("refused: %v", err)
		}
	})
	t.Run("status write", func(t *testing.T) {
		obj := get(t)
		_ = unstructured.SetNestedSlice(obj.Object, []any{map[string]any{
			"type": "Ready", "status": "True", "reason": "Ready", "message": "",
			"lastTransitionTime": "2026-12-23T00:00:00Z",
		}}, "status", "conditions")
		if err := c.Status().Update(ctx, obj); err != nil {
			t.Errorf("refused: %v", err)
		}
	})
	t.Run("spec edit outside labels", func(t *testing.T) {
		obj := get(t)
		_ = unstructured.SetNestedSlice(obj.Object, []any{int64(7)}, "spec", "firewallIDs")
		if err := c.Update(ctx, obj); err != nil {
			t.Errorf("refused: %v", err)
		}
	})
	t.Run("labels edit keeping the provider key", func(t *testing.T) {
		obj := get(t)
		_ = unstructured.SetNestedField(obj.Object, "staging", "spec", "labels", "env")
		if err := c.Update(ctx, obj); err == nil {
			t.Error("admitted a spec.labels edit that keeps karpenter.sh/nodepool")
		}
	})
	t.Run("removing the provider key", func(t *testing.T) {
		obj := get(t)
		unstructured.RemoveNestedField(obj.Object, "spec", "labels", apiv1.ServerLabelNodePool)
		if err := c.Update(ctx, obj); err != nil {
			t.Fatalf("refused: %v", err)
		}
		labels, _, _ := unstructured.NestedStringMap(get(t).Object, "spec", "labels")
		if len(labels) != 1 || labels["env"] != "prod" {
			t.Errorf("spec.labels = %v, want only env=prod", labels)
		}
	})
}

// startCRDEnv starts an API server with the shipped HCloudNodeClass CRD,
// changed by edit first when edit is not nil, and returns a client for it.
func startCRDEnv(t *testing.T, edit func(*apiextensionsv1.CustomResourceDefinition)) client.Client {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; run make test-envtest")
	}
	crd := readShippedCRD(t)
	if edit != nil {
		edit(crd)
	}
	env := &envtest.Environment{CRDs: []*apiextensionsv1.CustomResourceDefinition{crd}}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("installing the CRD: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	s := runtime.NewScheme()
	if err := apiextensionsv1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	c, err := client.New(cfg, client.Options{Scheme: s})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func readShippedCRD(t *testing.T) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	raw, err := os.ReadFile(shippedCRDPath)
	if err != nil {
		t.Fatal(err)
	}
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := yaml.Unmarshal(raw, crd); err != nil {
		t.Fatal(err)
	}
	return crd
}

func nodeClassWithLabels(name string, labels map[string]any) *unstructured.Unstructured {
	spec := map[string]any{
		"locations":     []any{"nbg1"},
		"networkID":     int64(1),
		"imageSelector": map[string]any{"family": "ubuntu"},
	}
	if labels != nil {
		spec["labels"] = labels
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "karpenter.hetzner.cloud/v1",
		"kind":       "HCloudNodeClass",
		"metadata":   map[string]any{"name": name},
		"spec":       spec,
	}}
}

// labelSuffix turns a label key or a case name into an object-name suffix.
func labelSuffix(s string) string {
	return strings.NewReplacer("/", "-", ".", "-", " ", "-").Replace(s)
}
