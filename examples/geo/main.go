// SPDX-License-Identifier: MIT

// Command geo shows a typed host binding. The Go types Point and DistanceArgs
// describe "app:geo" once; they give the JSON bridge at runtime and the
// TypeScript declarations that geo.DTS() prints. The script measures the
// great-circle distance between two cities through it.
//
//	go run ./examples/geo -from london -to paris
package main

import (
	"context"
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/JayJamieson/ajar/host"
	"github.com/JayJamieson/ajar/platform"
	"github.com/JayJamieson/ajar/sandbox"
	"github.com/JayJamieson/ajar/source"
)

//go:embed scripts
var scripts embed.FS

// Point is a position in degrees.
type Point struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}

// DistanceArgs is the argument of app:geo's distance.
type DistanceArgs struct{ A, B Point }

var geo = host.NewModule("app:geo").Func("distance", host.Fn(
	func(ctx context.Context, a DistanceArgs) (float64, error) {
		return haversine(a.A, a.B), nil
	}))

// earthRadius is the mean radius of the Earth in kilometres.
const earthRadius = 6371.0

// haversine returns the great-circle distance between a and b in kilometres.
func haversine(a, b Point) float64 {
	rad := func(deg float64) float64 { return deg * math.Pi / 180 }
	dLat, dLon := rad(b.Lat-a.Lat), rad(b.Lon-a.Lon)
	h := math.Pow(math.Sin(dLat/2), 2) + math.Cos(rad(a.Lat))*math.Cos(rad(b.Lat))*math.Pow(math.Sin(dLon/2), 2)
	return 2 * earthRadius * math.Asin(math.Sqrt(h))
}

var cities = map[string]Point{
	"london":   {51.5074, -0.1278},
	"paris":    {48.8566, 2.3522},
	"tokyo":    {35.6762, 139.6503},
	"sydney":   {-33.8688, 151.2093},
	"new-york": {40.7128, -74.0060},
}

// run measures the distance from a to b by calling the script's measure in a
// fresh sandbox.
func run(ctx context.Context, a, b Point) (float64, error) {
	sub, err := fs.Sub(scripts, "scripts")
	if err != nil {
		return 0, err
	}
	sb, err := sandbox.New(sandbox.Config{
		Source:  source.FS(sub),
		Globals: []sandbox.Installer{platform.Core(), geo},
	})
	if err != nil {
		return 0, err
	}
	defer sb.Close()
	if err := sb.Load(ctx, "main.js"); err != nil {
		return 0, err
	}
	ja, err := json.Marshal(a)
	if err != nil {
		return 0, err
	}
	jb, err := json.Marshal(b)
	if err != nil {
		return 0, err
	}
	res, err := sb.Call(ctx, "measure", ja, jb)
	if err != nil {
		return 0, err
	}
	var km float64
	if err := json.Unmarshal(res, &km); err != nil {
		return 0, fmt.Errorf("measure returned %s: %w", res, err)
	}
	return km, nil
}

func main() {
	from := flag.String("from", "london", "city to measure from")
	to := flag.String("to", "paris", "city to measure to")
	flag.Parse()
	a, okA := cities[*from]
	b, okB := cities[*to]
	if !okA || !okB {
		log.Fatalf("unknown city; choose from %s", strings.Join(slices.Sorted(maps.Keys(cities)), ", "))
	}
	fmt.Print(geo.DTS())
	km, err := run(context.Background(), a, b)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("geo: %s to %s is %.1f km\n", *from, *to, km)
}
