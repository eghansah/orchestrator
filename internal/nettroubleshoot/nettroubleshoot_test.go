package nettroubleshoot

import (
	"reflect"
	"testing"
)

func TestDefaultNetworkCombos(t *testing.T) {
	cases := []struct {
		name string
		nets []string
		want [][]string
	}{
		{
			name: "bridge and mesh0 both present: individual + combined",
			nets: []string{"bridge", "mesh0"},
			want: [][]string{{"bridge"}, {"mesh0"}, {"bridge", "mesh0"}},
		},
		{
			name: "bridge only: no combined combo",
			nets: []string{"bridge"},
			want: [][]string{{"bridge"}},
		},
		{
			name: "extra network alongside bridge+mesh0: still just one combined combo",
			nets: []string{"bridge", "mesh0", "custom0"},
			want: [][]string{{"bridge"}, {"mesh0"}, {"custom0"}, {"bridge", "mesh0"}},
		},
		{
			name: "no networks",
			nets: nil,
			want: nil,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			report := &Report{}
			for _, n := range c.nets {
				report.Networks = append(report.Networks, NetworkInfo{Name: n})
			}
			got := DefaultNetworkCombos(report)
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("DefaultNetworkCombos() = %v, want %v", got, c.want)
			}
		})
	}
}
