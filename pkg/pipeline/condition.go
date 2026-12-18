package pipeline

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// a quoted value can hold && or || or brackets without them meaning anything
var conditionTokens = regexp.MustCompile(`\s*(?:(&&|\|\||==|!=|\(|\))|"([^"]*)"|([^\s=!"&|()]+))`)

// either one comparison of a path to a value, or parts joined by && or ||
type Condition struct {
	path    string
	isEqual bool
	value   string
	isAnd   bool
	parts   []*Condition
}

type tokenKind int

const (
	operatorToken tokenKind = iota
	valueToken
	pathToken
)

type token struct {
	kind tokenKind
	text string
}

type conditionParser struct {
	tokens []token
	at     int
}

// an empty condition gives nil, so a step without an if always runs and one without an approval never waits
func ParseCondition(text string) (*Condition, error) {
	if text == "" {
		return nil, nil
	}
	tokens, ok := tokenise(text)
	p := &conditionParser{tokens: tokens}
	var condition *Condition
	if ok {
		condition, ok = p.either()
	}
	if !ok || p.at != len(tokens) {
		return nil, fmt.Errorf("%q isn't a condition, it needs comparisons like path == \"value\" or path != \"value\", joined by && or || and grouped with brackets", text)
	}
	return condition, nil
}

// every match has to start where the last one ended, anything left over between them isn't a condition
func tokenise(text string) ([]token, bool) {
	var tokens []token
	end := 0
	for _, match := range conditionTokens.FindAllStringSubmatchIndex(text, -1) {
		if match[0] != end {
			return nil, false
		}
		end = match[1]
		switch {
		case match[2] >= 0:
			tokens = append(tokens, token{kind: operatorToken, text: text[match[2]:match[3]]})
		case match[4] >= 0:
			tokens = append(tokens, token{kind: valueToken, text: text[match[4]:match[5]]})
		default:
			tokens = append(tokens, token{kind: pathToken, text: text[match[6]:match[7]]})
		}
	}
	return tokens, strings.TrimSpace(text[end:]) == ""
}

func (p *conditionParser) isAt(operator string) bool {
	return p.at < len(p.tokens) && p.tokens[p.at].kind == operatorToken && p.tokens[p.at].text == operator
}

func (p *conditionParser) take(kind tokenKind) (string, bool) {
	if p.at >= len(p.tokens) || p.tokens[p.at].kind != kind {
		return "", false
	}
	p.at++
	return p.tokens[p.at-1].text, true
}

// || joins groups of &&, which is what makes && bind tighter
func (p *conditionParser) either() (*Condition, bool) {
	return p.joined("||", false, p.both)
}

func (p *conditionParser) both() (*Condition, bool) {
	return p.joined("&&", true, p.single)
}

func (p *conditionParser) joined(operator string, isAnd bool, part func() (*Condition, bool)) (*Condition, bool) {
	first, ok := part()
	if !ok {
		return nil, false
	}
	parts := []*Condition{first}
	for p.isAt(operator) {
		p.at++
		next, ok := part()
		if !ok {
			return nil, false
		}
		parts = append(parts, next)
	}
	if len(parts) == 1 {
		return first, true
	}
	return &Condition{isAnd: isAnd, parts: parts}, true
}

func (p *conditionParser) single() (*Condition, bool) {
	if p.isAt("(") {
		p.at++
		inner, ok := p.either()
		if !ok || !p.isAt(")") {
			return nil, false
		}
		p.at++
		return inner, true
	}
	path, ok := p.take(pathToken)
	if !ok {
		return nil, false
	}
	operator, ok := p.take(operatorToken)
	if !ok || (operator != "==" && operator != "!=") {
		return nil, false
	}
	value, ok := p.take(valueToken)
	if !ok {
		return nil, false
	}
	return &Condition{path: path, isEqual: operator == "==", value: value}, true
}

func (c *Condition) Paths() []string {
	if c.parts == nil {
		return []string{c.path}
	}
	var paths []string
	for _, part := range c.parts {
		paths = append(paths, part.Paths()...)
	}
	return paths
}

func (c *Condition) Holds(values map[string]string) bool {
	if c.parts == nil {
		return (values[c.path] == c.value) == c.isEqual
	}
	// && stops at the first part that's false, || at the first that's true
	for _, part := range c.parts {
		if part.Holds(values) != c.isAnd {
			return !c.isAnd
		}
	}
	return c.isAnd
}

func (s Step) Conditions() (onlyIf, approval *Condition, err error) {
	if onlyIf, err = ParseCondition(s.If); err == nil {
		approval, err = ParseCondition(s.Approval)
	}
	return onlyIf, approval, err
}

func (n *Node) ConditionPaths() []string {
	var paths []string
	for _, step := range n.Steps {
		onlyIf, approval, err := step.Conditions()
		// Validate reports a condition that isn't one
		if err != nil {
			continue
		}
		for _, condition := range []*Condition{onlyIf, approval} {
			if condition == nil {
				continue
			}
			for _, path := range condition.Paths() {
				if !slices.Contains(paths, path) {
					paths = append(paths, path)
				}
			}
		}
	}
	return paths
}
