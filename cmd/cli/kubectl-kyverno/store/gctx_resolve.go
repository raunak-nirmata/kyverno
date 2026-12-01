package store

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/kyverno/kyverno/cmd/cli/kubectl-kyverno/apis/v1alpha1"
	"github.com/kyverno/kyverno/pkg/cel/compiler"
	"github.com/kyverno/kyverno/pkg/cel/requestbudget"
	gctxstore "github.com/kyverno/kyverno/pkg/globalcontext/store"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

func ResolveGlobalContextMockData(entry v1alpha1.GlobalContextEntryValue) (interface{}, error) {
	// Route to the resources path when inline K8s manifests are provided.
	if entry.Resources != nil {
		return resolveResourcesMockData(entry)
	}
	return resolveDataMockData(entry)
}

// resolveDataMockData handles the existing data: path (arbitrary JSON root).
func resolveDataMockData(entry v1alpha1.GlobalContextEntryValue) (interface{}, error) {
	if entry.Data == nil {
		if len(entry.Projections) > 0 {
			return nil, fmt.Errorf("globalContextEntries %q: data is required when projections are set", entry.Name)
		}
		return nil, nil
	}
	root, err := v1alpha1.RawExtensionToObject(*entry.Data)
	if err != nil {
		return nil, fmt.Errorf("globalContextEntries %q: %w", entry.Name, err)
	}
	if root == nil {
		return nil, nil
	}
	return applyProjections(entry, root)
}

// resolveResourcesMockData decodes inline resources to []interface{},
// matching the shape returned by the real k8sresource entry.
func resolveResourcesMockData(entry v1alpha1.GlobalContextEntryValue) (interface{}, error) {
	list, err := rawExtensionListToObjects(entry.Resources)
	if err != nil {
		return nil, fmt.Errorf("globalContextEntries %q resources: %w", entry.Name, err)
	}
	return applyProjections(entry, list)
}

// applyProjections applies the projections to the resolved root data.
// Shared by both data and resources paths.
func applyProjections(entry v1alpha1.GlobalContextEntryValue, root interface{}) (interface{}, error) {
	if len(entry.Projections) == 0 {
		return root, nil
	}
	// One shared CEL cost ceiling for every projection in this entry, matching
	// buildGlobalContextStore - otherwise an entry with N CEL projections would get N
	// independent budgets instead of one ceiling for the whole entry.
	ctx, release := requestbudget.EnsureBackground(context.Background())
	defer release()
	out := make(map[string]interface{}, len(entry.Projections))
	for _, p := range entry.Projections {
		if p.Name == "" {
			return nil, fmt.Errorf("globalContextEntries %q projection name must not be empty", entry.Name)
		}
		v, err := evaluateMockProjection(ctx, entry.Name, p, root)
		if err != nil {
			return nil, err
		}
		out[p.Name] = v
	}
	return out, nil
}

// evaluateMockProjection evaluates one mock projection against root through the same
// compiled-CEL-program path (compiler.CompileGlobalContextProjection +
// gctxstore.Projection.Evaluate) the real GlobalContextEntry controller and `kyverno apply`'s
// buildGlobalContextStore use. ctx carries the budget shared across every projection of this entry.
func evaluateMockProjection(ctx context.Context, entryName string, p v1alpha1.GlobalContextProjection, root interface{}) (interface{}, error) {
	if p.Expression == "" {
		return nil, fmt.Errorf("globalContextEntries %q projection %q: expression is required", entryName, p.Name)
	}
	prog, errs := compiler.CompileGlobalContextProjection(field.NewPath("expression"), p.Expression)
	if len(errs) > 0 {
		return nil, fmt.Errorf("globalContextEntries %q projection %q expression %q: %w", entryName, p.Name, p.Expression, errs.ToAggregate())
	}
	v, err := (gctxstore.Projection{Name: p.Name, Program: prog}).Evaluate(ctx, root)
	if err != nil {
		return nil, fmt.Errorf("globalContextEntries %q projection %q expression %q: %w", entryName, p.Name, p.Expression, err)
	}
	return v, nil
}

// rawExtensionListToObjects decodes []RawExtension into []interface{}.
func rawExtensionListToObjects(resources []runtime.RawExtension) ([]interface{}, error) {
	list := make([]interface{}, 0, len(resources))
	for i, r := range resources {
		if len(r.Raw) == 0 {
			return nil, fmt.Errorf("resources[%d]: empty resource", i)
		}
		var obj map[string]interface{}
		if err := json.Unmarshal(r.Raw, &obj); err != nil {
			return nil, fmt.Errorf("resources[%d]: invalid JSON: %w", i, err)
		}
		if obj == nil {
			return nil, fmt.Errorf("resources[%d]: resource must be a JSON object, got null", i)
		}
		list = append(list, obj)
	}
	return list, nil
}
