package cluster

import (
	"errors"
	"strings"
	"testing"

	"github.com/spf13/viper"
)

func TestParametersAreText(t *testing.T) {
	viper.Set("cluster.template", "spec:\n  a: {{ chihiro.a }}\n  b: x-{{ chihiro.version }}\n")
	t.Cleanup(viper.Reset)
	render := func(version, value string) (map[string]any, error) {
		object, _, err := (&Manager{}).buildClusterObject(CreateClusterRequest{
			Name: "c", Version: version, Parameters: map[string]string{"a": value},
		})
		if err != nil {
			return nil, err
		}
		return object.Object["spec"].(map[string]any), nil
	}

	spec, err := render("v1", "{{ chihiro.name }}-{{ chihiro.version }}")
	if err != nil || spec["a"] != "c-v1" || spec["b"] != "x-v1" {
		t.Errorf("values may refer to others: %v %v", spec, err)
	}
	for _, value := range []string{"x\n  extra: y", "x\r  extra: y", "x\u2028  extra: y"} {
		if spec, err := render("v1", value); err == nil {
			t.Errorf("%q added a field: %v", value, spec)
		}
		if spec, err := render(value, "x"); err == nil {
			t.Errorf("%q as a version added a field: %v", value, spec)
		}
	}
	// Each round would multiply the size by 8.
	if _, err := render("v1", strings.Repeat("{{ chihiro.a }}", 8)); !errors.Is(err, errTooLarge) {
		t.Errorf("a value that contains itself: %v", err)
	}
}
