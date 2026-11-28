package classify

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"time"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/ext"
	"github.com/bmatcuk/doublestar/v4"

	"github.com/kjulin/firehose/internal/config"
)

// Ids of the built-in rules.
const (
	ProtectedPathsID = "firehose-protected-paths"
	NoRuleMatchedID  = "firehose-no-rule-matched"
)

// Fired is a rule that applied, with the tier it asked for.
type Fired struct {
	ID, Tier, Reason string
}

// Outcome is the result of the rules pass. Fired is sorted highest tier
// first, then built-in rules before policy rules in policy order.
type Outcome struct {
	Tier  string
	Fired []Fired
}

// env is the CEL environment for rules. `diff` is a typed object, so a
// misspelled field is a compile error.
var env = sync.OnceValues(func() (*cel.Env, error) {
	return cel.NewEnv(
		ext.NativeTypes(reflect.TypeFor[DiffFacts](), ext.ParseStructTag("json")),
		cel.Variable("files", cel.ListType(cel.StringType)),
		cel.Variable("diff", cel.ObjectType("classify.DiffFacts")),
		cel.Variable("author", cel.StringType),
		cel.Variable("labels", cel.ListType(cel.StringType)),
		cel.Variable("target_branch", cel.StringType),
		cel.Variable("draft", cel.BoolType),
		cel.Function("glob", cel.Overload("glob_string_string",
			[]*cel.Type{cel.StringType, cel.StringType}, cel.BoolType,
			cel.BinaryBinding(func(path, pattern ref.Val) ref.Val {
				ok, err := doublestar.Match(pattern.Value().(string), path.Value().(string))
				if err != nil {
					return types.NewErr("glob: bad pattern %q", pattern.Value())
				}
				return types.Bool(ok)
			}))),
	)
})

// compile parses and type-checks a boolean expression.
func compile(expr string) (cel.Program, error) {
	e, err := env()
	if err != nil {
		return nil, err
	}
	ast, iss := e.Compile(expr)
	if iss.Err() != nil {
		return nil, iss.Err()
	}
	if !ast.OutputType().IsExactType(cel.BoolType) {
		return nil, fmt.Errorf("must be a boolean expression, got %s", ast.OutputType())
	}
	return e.Program(ast, cel.CostLimit(CostLimit), cel.InterruptCheckFrequency(100))
}

// CostLimit is the CEL runtime cost one expression may spend, and
// EvalTimeout the time it may take. Expressions can come from a merge
// request (its own policy, checked against its own fixtures), so neither may
// be unbounded. A typical rule costs a few units per changed file. An
// expression that hits a limit fails to evaluate, which fails safe to the top
// tier.
const (
	CostLimit   = 5_000_000
	EvalTimeout = 10 * time.Second
)

func eval(prg cel.Program, f Facts) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), EvalTimeout)
	defer cancel()
	out, _, err := prg.ContextEval(ctx, map[string]any{
		"files":         f.Files,
		"diff":          &f.Diff,
		"author":        f.Author,
		"labels":        f.Labels,
		"target_branch": f.TargetBranch,
		"draft":         f.Draft,
	})
	if err != nil {
		return false, err
	}
	b, ok := out.Value().(bool)
	if !ok {
		return false, fmt.Errorf("result is %s, not bool", out.Type().TypeName())
	}
	return b, nil
}

// Evaluate runs every rule; the highest tier that fires wins. A built-in rule
// (ProtectedPathsID) always fires the top tier when a changed path matches
// p.ProtectedGlobs(). The result fails safe to the top tier when no rule fires
// (NoRuleMatchedID) or when a rule fails at evaluation time, which is reported
// as a Fired entry under that rule's id. An error is returned only for a
// policy Validate would reject.
func Evaluate(p *config.RepoPolicy, f Facts) (Outcome, error) {
	if len(p.Tiers) == 0 {
		return Outcome{}, errors.New("policy has no tiers")
	}
	top := p.TopTier()
	var fired []Fired
	if path, ok := matchAny(p.ProtectedGlobs(), f.Files); ok {
		fired = append(fired, Fired{ProtectedPathsID, top, fmt.Sprintf("protected path changed: %s", path)})
	}
	for _, r := range p.Classifier.Rules {
		if p.TierIndex(r.Tier) < 0 {
			return Outcome{}, fmt.Errorf("classifier.rules[%s]: unknown tier %q", r.ID, r.Tier)
		}
		prg, err := compile(r.When)
		if err != nil {
			return Outcome{}, fmt.Errorf("classifier.rules[%s]: %w", r.ID, err)
		}
		ok, err := eval(prg, f)
		switch {
		case err != nil:
			fired = append(fired, Fired{r.ID, top, fmt.Sprintf("rule failed to evaluate, assuming %s: %v", top, err)})
		case ok:
			reason := r.Reason
			if reason == "" {
				reason = r.When
			}
			fired = append(fired, Fired{r.ID, r.Tier, reason})
		}
	}
	if len(fired) == 0 {
		fired = append(fired, Fired{NoRuleMatchedID, top, fmt.Sprintf("no rule matched, assuming %s", top)})
	}
	slices.SortStableFunc(fired, func(a, b Fired) int { return p.TierIndex(b.Tier) - p.TierIndex(a.Tier) })
	return Outcome{Tier: fired[0].Tier, Fired: fired}, nil
}

// Enabled evaluates p.EnabledWhen; an empty expression means enabled. Any
// error yields false together with the error.
func Enabled(p *config.RepoPolicy, f Facts) (bool, error) {
	if p.EnabledWhen == "" {
		return true, nil
	}
	prg, err := compile(p.EnabledWhen)
	if err != nil {
		return false, fmt.Errorf("enabled_when: %w", err)
	}
	ok, err := eval(prg, f)
	if err != nil {
		return false, fmt.Errorf("enabled_when: %w", err)
	}
	return ok, nil
}

// Validate compiles enabled_when and every rule, checking each is a boolean
// expression, and checks the migrations and ci_files globs. It returns all
// errors joined, each naming the rule id or field.
func Validate(p *config.RepoPolicy) error {
	var errs []error
	if p.EnabledWhen != "" {
		if _, err := compile(p.EnabledWhen); err != nil {
			errs = append(errs, fmt.Errorf("enabled_when: %w", err))
		}
	}
	for _, r := range p.Classifier.Rules {
		if _, err := compile(r.When); err != nil {
			errs = append(errs, fmt.Errorf("classifier.rules[%s]: %w", r.ID, err))
		}
	}
	for field, globs := range map[string][]string{"classifier.migrations": p.Classifier.Migrations, "ci_files": p.CIFiles} {
		for _, g := range globs {
			if !doublestar.ValidatePattern(g) {
				errs = append(errs, fmt.Errorf("%s: bad glob %q", field, g))
			}
		}
	}
	return errors.Join(errs...)
}
