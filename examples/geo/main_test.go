// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"math"
	"strings"
	"testing"

	"github.com/JayJamieson/ajar/internal/leakcheck"
)

func TestDistance(t *testing.T) {
	leakcheck.Check(t)
	tests := []struct {
		name string
		a, b Point
		want float64
	}{
		// A quarter of a meridian is pi/2 times the radius.
		{"equator to north pole", Point{0, 0}, Point{90, 0}, math.Pi / 2 * 6371},
		// Published great-circle distance, about 344 km.
		{"london to paris", cities["london"], cities["paris"], 343.6},
		{"same point", cities["tokyo"], cities["tokyo"], 0},
	}
	for _, tt := range tests {
		got, err := run(context.Background(), tt.a, tt.b)
		if err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		if math.Abs(got-tt.want) > 1 {
			t.Errorf("%s: distance %.2f km, want %.2f km to within 1 km", tt.name, got, tt.want)
		}
	}
}

func TestDTSDeclaresTheBinding(t *testing.T) {
	dts := geo.DTS()
	for _, want := range []string{
		`declare module "app:geo"`,
		"interface DistanceArgs",
		"interface Point",
		"function distance(args: DistanceArgs): Promise<number>",
	} {
		if !strings.Contains(dts, want) {
			t.Errorf("geo.DTS() lacks %q:\n%s", want, dts)
		}
	}
}
