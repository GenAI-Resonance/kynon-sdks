package kynon

import (
	"encoding/json"
	"os"
	"os/exec"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func loadContract(t *testing.T) map[string]any {
	t.Helper()
	data, err := os.ReadFile("contract/public-api.json")
	if err != nil {
		t.Fatal(err)
	}
	var spec map[string]any
	if err := json.Unmarshal(data, &spec); err != nil {
		t.Fatal(err)
	}
	return spec
}

// TestTheGeneratedLayerIsWhatTheContractGenerates is the drift check: regenerate from contract/public-api.json and
// compare. It needs python3 (the generator's language); CI also runs `python3 go/scripts/generate.py --check` itself.
func TestTheGeneratedLayerIsWhatTheContractGenerates(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3 here: the CI step runs the drift check")
	}
	out, err := exec.Command(py, "scripts/generate.py", "--check").CombinedOutput()
	if err != nil {
		t.Fatalf("%s", out)
	}
}

func TestEveryPublicOperationIsInTheTableWithItsContractsFacts(t *testing.T) {
	spec := loadContract(t)
	want := map[string]map[string]any{}
	for path, methods := range spec["paths"].(map[string]any) {
		for method, op := range methods.(map[string]any) {
			o := op.(map[string]any)
			x := o["x-sdk"].(map[string]any)
			f := map[string]any{"method": strings.ToUpper(method), "path": path, "reach": x["reach"], "idempotent": x["idempotent"] == true}
			if pg, ok := x["pagination"].(map[string]any); ok {
				f["style"], f["items"] = pg["style"], pg["items"]
			}
			if k, ok := x["idempotency_key"].(string); ok {
				f["key"] = k
			}
			f["deprecated"] = o["deprecated"] == true
			want[o["operationId"].(string)] = f
		}
	}
	reach := map[reach]string{reachKey: "key", reachToken: "token", reachOpen: "open"}
	got := map[string]map[string]any{}
	for _, o := range allOperations {
		f := map[string]any{"method": o.method, "path": o.path, "reach": reach[o.reach], "idempotent": o.idempotent, "deprecated": o.deprecated}
		if o.pagination != nil {
			f["style"], f["items"] = o.pagination.style, o.pagination.items
		}
		if o.idempotencyKey != "" {
			f["key"] = o.idempotencyKey
		}
		got[o.name] = f
	}
	if !reflect.DeepEqual(got, want) {
		var names []string
		for n := range want {
			if !reflect.DeepEqual(got[n], want[n]) {
				names = append(names, n)
			}
		}
		sort.Strings(names)
		t.Fatalf("the table differs from the contract (%d vs %d operations): %v", len(got), len(want), names)
	}
}

func TestTheStreamsAreTheContractsAndTheChatEventsAreItsUnion(t *testing.T) {
	spec := loadContract(t)
	chat := map[string]bool{}
	for _, methods := range spec["paths"].(map[string]any) {
		for _, op := range methods.(map[string]any) {
			o := op.(map[string]any)
			if _, ok := o["x-sdk"].(map[string]any)["stream"]; ok {
				chat[o["operationId"].(string)] = true
			}
		}
	}
	for _, o := range allOperations {
		if (o.kind == kindChat) != chat[o.name] {
			t.Errorf("%s: kind %d, contract stream %v", o.name, o.kind, chat[o.name])
		}
	}
	mapping := spec["components"].(map[string]any)["schemas"].(map[string]any)["ChatEvent"].(map[string]any)["discriminator"].(map[string]any)["mapping"].(map[string]any)
	if len(mapping) != 18 {
		t.Fatalf("the contract's ChatEvent has %d events", len(mapping))
	}
	for typ := range mapping {
		ev := newChatEvent(typ)
		if ev == nil || ev.EventType() != typ {
			t.Errorf("event %q is not decoded", typ)
		}
	}
	if newChatEvent("nope") != nil {
		t.Error("an unknown type decoded")
	}
}

func TestAPaginatedOperationsItemsFieldIsAFieldOfItsAnswer(t *testing.T) {
	spec := loadContract(t)
	schemas := spec["components"].(map[string]any)["schemas"].(map[string]any)
	for path, methods := range spec["paths"].(map[string]any) {
		for _, op := range methods.(map[string]any) {
			o := op.(map[string]any)
			pg, ok := o["x-sdk"].(map[string]any)["pagination"].(map[string]any)
			if !ok || pg["items"] == "$" {
				continue
			}
			schema := o["responses"].(map[string]any)["200"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
			ref, _ := schema["$ref"].(string)
			if ref == "" {
				continue // an untyped envelope (OW-CORE-48): nothing to hold the field to
			}
			props := schemas[ref[strings.LastIndex(ref, "/")+1:]].(map[string]any)["properties"].(map[string]any)
			if _, ok := props[pg["items"].(string)]; !ok {
				t.Errorf("%s: items %q is not a field of %s", path, pg["items"], ref)
			}
		}
	}
}

func TestTheVersionsAreConsistent(t *testing.T) {
	if userAgent != "kynon-go/"+Version || !APIVersionSupported(MinAPIVersion+".0") || APIVersionSupported("0.138.0") || APIVersionSupported("1.0.0") {
		t.Fatal("the supported range does not match its constants")
	}
	if SupportedAPI != ">="+MinAPIVersion+",<"+maxAPIExclusive {
		t.Fatal(SupportedAPI)
	}
}
