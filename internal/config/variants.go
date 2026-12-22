package config

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
)

// Variant is one of the ways a sequence splits its people between: as the sequence is but for what it changes, or
// nothing at all.
type Variant struct {
	Name string `json:"name"`
	// Weight is its share of the people, against the other variants' weights.
	Weight int `json:"weight"`
	// Holdout sends its people nothing, to compare the rest with.
	Holdout bool `json:"holdout"`
	// Changes are to the sequence's steps, by name.
	Changes map[string]*Change `json:"steps"`

	steps []*Step
}

// Change is what a variant does differently in a step. What it leaves out stays as the step has it.
type Change struct {
	Delay    string `json:"delay"`
	Subject  string `json:"subject"`
	Text     string `json:"text"`
	TextFile string `json:"text_file"`
}

// applied is a step with the change made.
func (c *Change) applied(step Step) Step {
	if c.Delay != "" {
		step.Delay = c.Delay
	}
	if c.Subject != "" {
		step.Subject = c.Subject
	}
	if c.Text != "" || c.TextFile != "" {
		step.Text, step.TextFile = c.Text, c.TextFile
	}
	return step
}

func (c *Config) checkVariants(folder string, sequence *Sequence) error {
	names := map[string]bool{}
	for _, variant := range sequence.Variants {
		if !namePattern.MatchString(variant.Name) || names[variant.Name] {
			return fmt.Errorf("variant name %q must be unique and match %s", variant.Name, namePattern)
		}
		names[variant.Name] = true
		if err := c.checkVariant(folder, sequence, variant); err != nil {
			return fmt.Errorf("variant %q: %w", variant.Name, err)
		}
	}
	return nil
}

func (c *Config) checkVariant(folder string, sequence *Sequence, variant *Variant) error {
	if variant.Weight < 1 {
		return errors.New("the weight must be 1 or more")
	}
	if variant.Holdout {
		if len(variant.Changes) > 0 {
			return errors.New("a holdout sends nothing, so it has no steps to change")
		}
		return nil
	}
	for name := range variant.Changes {
		if step, _ := stepOf(sequence.Steps, name); step == nil {
			return fmt.Errorf("the sequence has no step %q", name)
		}
	}
	for _, step := range sequence.Steps {
		if change := variant.Changes[step.Name]; change != nil {
			changed := change.applied(*step)
			if err := c.checkStep(folder, &changed); err != nil {
				return fmt.Errorf("step %q: %w", step.Name, err)
			}
			step = &changed
		}
		variant.steps = append(variant.steps, step)
	}
	return nil
}

// Assign picks a person's variant by a hash of the sequence and the person, so it is always the same one while the
// variants stay as they are. It is nil when the sequence has none.
func (s *Sequence) Assign(person string) *Variant {
	var total uint64
	for _, variant := range s.Variants {
		total += uint64(variant.Weight) //nolint:gosec // Checked to be 1 or more.
	}
	if total == 0 {
		return nil
	}
	sum := sha256.Sum256([]byte(s.Name + "\n" + person))
	at := binary.BigEndian.Uint64(sum[:]) % total
	for _, variant := range s.Variants {
		weight := uint64(variant.Weight) //nolint:gosec // Checked to be 1 or more.
		if at < weight {
			return variant
		}
		at -= weight
	}
	return nil
}

// First is the step the people of a variant start with, or of no variant: nil is a holdout's.
func (s *Sequence) First(variant *Variant) *Step {
	switch {
	case variant == nil:
		return s.Steps[0]
	case variant.Holdout:
		return nil
	default:
		return variant.steps[0]
	}
}

// Step finds a step by its name, and the one after it, as a variant has them. Someone in a variant the config no
// longer has goes on with the sequence as it is.
func (s *Sequence) Step(variant, name string) (step, next *Step) {
	for _, each := range s.Variants {
		if each.Name == variant && !each.Holdout {
			return stepOf(each.steps, name)
		}
	}
	return stepOf(s.Steps, name)
}

func stepOf(steps []*Step, name string) (step, next *Step) {
	for index, candidate := range steps {
		if candidate.Name != name {
			continue
		}
		if index+1 < len(steps) {
			next = steps[index+1]
		}
		return candidate, next
	}
	return nil, nil
}
