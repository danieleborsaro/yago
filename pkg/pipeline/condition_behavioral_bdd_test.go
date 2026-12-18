package pipeline

import (
	"reflect"
	"strings"
	"testing"
)

func TestCondition_ComparesAnEnvironmentsConfiguration_BehavioralBDD(t *testing.T) {
	contract := BehavioralContract{
		Behavior:        "A condition compares config values with == and != and joins the comparisons with && and ||, grouped with brackets",
		CurrentImpl:     "ParseCondition tokenises the text and parses || over && over a bracketed group or a comparison, and Holds walks the tree",
		ExpectedOutcome: "&& binds tighter than ||, brackets group what they hold, a quoted value can hold && or || itself, and anything else is refused",
		Rationale:       "What runs where is decided from the environment's own configuration, so the condition has to read the way people expect it to",
	}
	t.Logf("BEHAVIORAL CONTRACT: %s", contract.Behavior)

	for _, tc := range []struct {
		name      string
		condition string
		values    map[string]string
		want      bool
	}{
		{name: "equal", condition: `tier == "production"`, values: map[string]string{"tier": "production"}, want: true},
		{name: "not equal", condition: `tier != "production"`, values: map[string]string{"tier": "production"}, want: false},
		{name: "and needs both", condition: `tier == "production" && region == "eu-west-1"`,
			values: map[string]string{"tier": "production", "region": "us-east-1"}, want: false},
		{name: "or needs either", condition: `tier == "production" || tier == "preproduction"`,
			values: map[string]string{"tier": "preproduction"}, want: true},
		{name: "and binds tighter than or", condition: `a == "1" || b == "1" && c == "1"`,
			values: map[string]string{"a": "0", "b": "1", "c": "0"}, want: false},
		{name: "or still wins on its own", condition: `a == "1" || b == "1" && c == "1"`,
			values: map[string]string{"a": "1", "b": "0", "c": "0"}, want: true},
		{name: "a quoted value with && in it", condition: `name == "this && that"`,
			values: map[string]string{"name": "this && that"}, want: true},
		{name: "brackets group an or before an and", condition: `(a == "1" || b == "1") && c == "1"`,
			values: map[string]string{"a": "1", "b": "0", "c": "0"}, want: false},
		{name: "brackets hold when the group and the rest do", condition: `(a == "1" || b == "1") && c == "1"`,
			values: map[string]string{"a": "0", "b": "1", "c": "1"}, want: true},
		{name: "brackets inside brackets", condition: `((a == "1") && (b != "1" || c == "1"))`,
			values: map[string]string{"a": "1", "b": "1", "c": "1"}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given: the condition
			condition, err := ParseCondition(tc.condition)
			if err != nil {
				t.Fatal(err)
			}

			// When: it's checked against the values
			got := condition.Holds(tc.values)

			// Then: it holds or it doesn't
			if got != tc.want {
				t.Fatalf("expected %s to be %v with %v", tc.condition, tc.want, tc.values)
			}
		})
	}

	t.Run("names every path it reads", func(t *testing.T) {
		// Given: a condition reading three paths
		condition, err := ParseCondition(`a == "1" || b.c == "1" && d.e.f != "1"`)
		if err != nil {
			t.Fatal(err)
		}

		// When: its paths are asked for
		// Then: they come in the order they're written
		if got, want := condition.Paths(), []string{"a", "b.c", "d.e.f"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("expected %v, got %v", want, got)
		}
	})

	for _, text := range []string{`production`, `tier = "production"`, `tier == production`, `tier == "production" &&`, `&& tier == "production"`,
		`(tier == "production"`, `tier == "production")`, `()`, `tier == "production" ! region == "eu-west-1"`, ` `} {
		t.Run("refuses "+text, func(t *testing.T) {
			// When: it's parsed
			_, err := ParseCondition(text)

			// Then: it fails saying what a condition looks like
			if err == nil || !strings.Contains(err.Error(), "isn't a condition") {
				t.Fatalf("expected an error saying %q isn't a condition, got %v", text, err)
			}
		})
	}
}
