package stackdeploy

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
)

// Prompter asks a person for a value. The CLI's reads the terminal with
// its echo off; tests pass a fake terminal.
type Prompter interface {
	// Secret shows prompt and returns the line typed, without its line
	// ending and without echoing it.
	Secret(prompt string) ([]byte, error)
}

// secretPrompt is the prompt for an application secret: its identity and
// the servers that read it.
func secretPrompt(secret *ir.StackSecret) string {
	return fmt.Sprintf("Value of %s (read by %s): ", secret.ID, strings.Join(secret.Readers, ", "))
}

// credentialPrompt is the prompt for a platform credential.
func credentialPrompt(c Credential) string {
	return fmt.Sprintf("%s (%s): ", c.Description, c.Secret)
}

// promptSecret asks for one value and stores it under id in the
// environment's target's secret store: a credential's value. An empty
// value is refused, and the value never reaches the log.
func promptSecret(ctx context.Context, s *session, p Prompter, id, prompt string) error {
	return promptInto(ctx, s, p, id, prompt, []secretStore{{target: s.target.Name, store: s.target.Secrets}})
}

// promptStackSecret asks for the value of an application secret and
// stores it in each store that holds it (storesOf): its readers' targets'
// (D63, issue #643).
func promptStackSecret(ctx context.Context, s *session, p Prompter, secret *ir.StackSecret) error {
	stores, err := s.storesOf(secret)
	if err != nil {
		return err
	}
	return promptInto(ctx, s, p, secret.ID, secretPrompt(secret), stores)
}

// promptInto asks for one value and stores it under id in each of stores.
func promptInto(ctx context.Context, s *session, p Prompter, id, prompt string, stores []secretStore) error {
	value, err := p.Secret(prompt)
	if err != nil {
		return fmt.Errorf("read the value of %s: %w", id, err)
	}
	if len(value) == 0 {
		return fmt.Errorf("no value entered for %s; nothing was stored", id)
	}
	for _, st := range stores {
		if err := st.store.Set(ctx, s.env, id, value); err != nil {
			if errors.Is(err, registry.ErrSecretNotCreated) {
				return fmt.Errorf("%s has nowhere to go yet: `stack deploy %s` creates an application secret's storage in its infrastructure step, "+
					"and `stack bootstrap %s` a credential's (%w)", id, s.env.Environment, s.env.Environment, err)
			}
			if st.target != s.target.Name {
				return fmt.Errorf("store %s in target %s: %w", id, st.target, err)
			}
			return fmt.Errorf("store %s: %w", id, err)
		}
		if st.target != s.target.Name {
			s.logf("stored a value of %s in target %s", id, st.target)
		} else {
			s.logf("stored a value of %s", id)
		}
	}
	return nil
}
