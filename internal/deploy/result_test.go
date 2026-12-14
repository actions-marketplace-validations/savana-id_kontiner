package deploy

import "testing"

func TestParse(t *testing.T) {
	r, err := Parse([]byte(`{"operationId":"op-1","box":"notes","phase":"Running","members":[{"kind":"Workload","name":"notes","phase":"Running"}]}`))
	if err != nil || r.OperationID != "op-1" || len(r.Members) != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	for _, bad := range []string{"", "nope", `{"box":"notes","phase":"Running"}`, `{"operationId":"op-1"}`} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
