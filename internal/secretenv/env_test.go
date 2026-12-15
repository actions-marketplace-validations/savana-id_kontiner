package secretenv

import (
	"reflect"
	"testing"
)

func TestMergeSecretEnvironment(t *testing.T) {
	base := []string{"PATH=/bin", "PORT=80"}
	env, err := Merge(base, map[string][]byte{"DATABASE_PASSWORD": []byte("a\nb")})
	if err != nil || !reflect.DeepEqual(env, []string{"DATABASE_PASSWORD=a\nb"}) {
		t.Fatal("secret env was not preserved")
	}
	for _, domains := range [][]map[string][]byte{
		{{"PORT": []byte("123")}},
		{{"X": []byte("x")}, {"X": []byte("y")}},
		{{"invalid.key": []byte("value")}},
		{{"X": []byte{0}}},
	} {
		if _, err := Merge(base, domains...); err == nil {
			t.Fatal("accepted invalid or colliding secret env")
		}
	}
}
