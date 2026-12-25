package storeutil

import (
	"context"
	"testing"
)

// storeLike mirrors the failstore.Store shape: a typed-nil pointer assigned
// to an interface is the exact bug IsNil exists to catch.
type storeLike interface {
	Save(ctx context.Context) error
}

type realStore struct{}

func (realStore) Save(ctx context.Context) error { return nil }

func TestIsNil(t *testing.T) {
	var nilPointer *realStore
	var nilInterface storeLike
	var nilMap map[string]string
	var nilSlice []string
	var nilChan chan int
	var nilFunc func()

	cases := []struct {
		name string
		in   any
		want bool
	}{
		{"nil interface", nil, true},
		{"typed nil pointer", nilPointer, true},
		{"typed nil in interface", nilInterface, true},
		{"nil map", nilMap, true},
		{"nil slice", nilSlice, true},
		{"nil chan", nilChan, true},
		{"nil func", nilFunc, true},
		{"real value", realStore{}, false},
		{"real pointer", &realStore{}, false},
		{"non-nil map", map[string]string{}, false},
		{"non-nil slice", []string{}, false},
		{"zero int", 0, false},
		{"empty string", "", false},
		{"false bool", false, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsNil(tc.in); got != tc.want {
				t.Fatalf("IsNil(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

// TestIsNilGuardsTypedNilPointerInInterface documents the regression the
// helper prevents: a nil *PostgresStore stored in a Store interface is not
// == nil (the interface carries a non-nil type descriptor), so a naive
// `v == nil` check misses it and wrapper methods nil-deref. IsNil must
// catch it via reflection.
func TestIsNilGuardsTypedNilPointerInInterface(t *testing.T) {
	var broken *realStore              // typed nil pointer
	var asInterface storeLike = broken // assigned into an interface, like a failed constructor result

	if !IsNil(asInterface) {
		t.Fatal("IsNil must report typed-nil interface values as nil")
	}
}
