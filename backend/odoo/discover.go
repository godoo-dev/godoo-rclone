package odoo

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/godoo-dev/godoo-rclone/internal/odoorpc"
	"github.com/rclone/rclone/fs"
	"golang.org/x/sync/errgroup"
)

// discoveryConcurrency bounds the parallel field lookups of one discovery.
const discoveryConcurrency = 8

// modelCache keeps the first successful discovery. The channel is a lock that
// a waiting caller can abandon when its context ends.
type modelCache struct {
	lock   chan struct{}
	done   bool
	models []string
}

func newModelCache() *modelCache {
	return &modelCache{lock: make(chan struct{}, 1)}
}

// get returns the cached models, or runs discover while other callers wait. A
// failure is not cached, so the next caller tries again.
func (c *modelCache) get(ctx context.Context, discover func(context.Context) ([]string, error)) ([]string, error) {
	select {
	case c.lock <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-c.lock }()
	if c.done {
		return c.models, nil
	}
	models, err := discover(ctx)
	if err != nil {
		return nil, err
	}
	c.models, c.done = models, true
	return models, nil
}

// rootModels returns the models listed at the root: the configured ones, or
// every chatter-enabled model the user can read when none are configured.
func (f *Fs) rootModels(ctx context.Context) ([]string, error) {
	if len(f.opt.Models) > 0 {
		return f.opt.Models, nil
	}
	models, err := f.discovered.get(ctx, func(ctx context.Context) ([]string, error) {
		return discoverModels(ctx, f.client)
	})
	if err != nil {
		// Never report a missing directory: rclone can take that for an empty one.
		return nil, fmt.Errorf("odoo: couldn't discover models (set the models option to skip discovery): %w", mapError(err, err))
	}
	return models, nil
}

// discoverModels asks Odoo for the models the user can read and keeps those
// with chatter of their own, sorted by name. Any failed lookup fails the whole
// discovery, so a partial list is never returned.
// atlas: base/available-models-internal-user
func discoverModels(ctx context.Context, c *odoorpc.Client) ([]string, error) {
	available, err := c.AvailableModels(ctx)
	if err != nil {
		return nil, err
	}
	if len(available) == 0 {
		// Odoo answers users who are not internal, such as portal users, with an empty list.
		return nil, fmt.Errorf("Odoo offers this user no models; discovery needs an internal user: %w", fs.ErrorPermissionDenied)
	}
	var candidates []string
	for _, model := range available {
		if modelRE.MatchString(model) {
			candidates = append(candidates, model)
		}
	}
	chatter := make([]bool, len(candidates))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(discoveryConcurrency)
	for i, model := range candidates {
		i, model := i, model
		g.Go(func() error {
			ok, err := hasOwnChatter(gctx, c, model)
			if err != nil {
				return fmt.Errorf("%s: %w", model, err)
			}
			chatter[i] = ok
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	var models []string
	for i, model := range candidates {
		if chatter[i] {
			models = append(models, model)
		}
	}
	sort.Strings(models)
	return models, nil
}

// hasOwnChatter reports whether model has a message_ids field of its own. A
// model that delegates to another through _inherits, as res.users does to
// res.partner, exposes the other model's messages as a related field. A field of
// that name can also hold something else: fetchmail.server's are outgoing mails.
// atlas: mail/message-ids-delegated-or-foreign
func hasOwnChatter(ctx context.Context, c *odoorpc.Client, model string) (bool, error) {
	var fields map[string]struct {
		Relation string `json:"relation"`
		Related  string `json:"related"`
	}
	if err := c.FieldsGet(ctx, model, []string{"message_ids"}, []string{"relation", "related"}, &fields); err != nil {
		return false, err
	}
	if fields == nil {
		return false, errors.New("fields_get returned no result")
	}
	field, ok := fields["message_ids"]
	return ok && field.Relation == "mail.message" && field.Related == "", nil
}
