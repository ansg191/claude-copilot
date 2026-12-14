// Package projecthooks keeps a webhook in every project where the bot is a
// Developer or above, and none anywhere else. Each webhook gets its own
// signing token, which is stored so the webhook handler can check the
// deliveries of that project.
package projecthooks

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"slices"
	"time"

	"github.com/ansg191/claude-copilot/internal/logging"
	"github.com/ansg191/claude-copilot/internal/storage"
)

// GitLabAPI is what the Reconciler asks and changes in GitLab.
// *gitlabadmin.Client satisfies it.
type GitLabAPI interface {
	// HasBotAccess reports whether the bot is a Developer or above in
	// project projectID.
	HasBotAccess(ctx context.Context, projectID int64) (bool, error)
	// ListBotProjects lists the projects where the bot is a Developer or
	// above.
	ListBotProjects(ctx context.Context) ([]int64, error)
	// ListGroupProjects lists the projects in group groupID and its
	// subgroups.
	ListGroupProjects(ctx context.Context, groupID int64) ([]int64, error)
	// SaveProjectHook makes sure project projectID has one webhook to url,
	// signed with signingToken.
	SaveProjectHook(ctx context.Context, projectID int64, url, signingToken string) error
	// RemoveProjectHooks deletes project projectID's webhooks to url.
	RemoveProjectHooks(ctx context.Context, projectID int64, url string) error
}

// Store keeps each project's signing token. *postgres.Store satisfies it.
type Store interface {
	// RunWithProjectLock runs fn while no one else changes projectID's
	// webhook.
	RunWithProjectLock(ctx context.Context, projectID int64, fn func() error) error
	// FindWebhookToken returns projectID's token, or storage.ErrNotFound.
	FindWebhookToken(ctx context.Context, projectID int64) (string, error)
	SaveWebhookToken(ctx context.Context, projectID int64, token string) error
	DeleteWebhookToken(ctx context.Context, projectID int64) error
	ListWebhookProjects(ctx context.Context) ([]int64, error)
}

// Reconciler adds and removes project webhooks.
type Reconciler struct {
	api     GitLabAPI
	store   Store
	hookURL string // where the webhooks send deliveries
}

// NewReconciler returns a Reconciler that points webhooks at hookURL.
func NewReconciler(api GitLabAPI, store Store, hookURL string) *Reconciler {
	return &Reconciler{api: api, store: store, hookURL: hookURL}
}

// ReconcileProject adds the webhook to project projectID if the bot is a
// Developer or above there, and removes it otherwise.
func (r *Reconciler) ReconcileProject(ctx context.Context, projectID int64) error {
	return r.store.RunWithProjectLock(ctx, projectID, func() error {
		hasAccess, err := r.api.HasBotAccess(ctx, projectID)
		if err != nil {
			return err
		}
		if hasAccess {
			return r.addHook(ctx, projectID)
		}
		return r.removeHook(ctx, projectID)
	})
}

// addHook adds or updates projectID's webhook. A project keeps its signing
// token; a new one gets a new token.
func (r *Reconciler) addHook(ctx context.Context, projectID int64) error {
	token, err := r.store.FindWebhookToken(ctx, projectID)
	isNew := errors.Is(err, storage.ErrNotFound)
	if err != nil && !isNew {
		return err
	}
	if isNew {
		// Store the token before GitLab has it, so the first delivery
		// signed with it can be checked.
		token = makeSigningToken()
		if err := r.store.SaveWebhookToken(ctx, projectID, token); err != nil {
			return err
		}
	}

	if err := r.api.SaveProjectHook(ctx, projectID, r.hookURL, token); err != nil {
		return err
	}
	logging.Get(ctx).Debug("projecthooks: saved webhook", "project", projectID, "new", isNew)
	return nil
}

// removeHook removes projectID's webhook and forgets its token.
func (r *Reconciler) removeHook(ctx context.Context, projectID int64) error {
	if err := r.api.RemoveProjectHooks(ctx, projectID, r.hookURL); err != nil {
		return err
	}
	if err := r.store.DeleteWebhookToken(ctx, projectID); err != nil {
		return err
	}
	logging.Get(ctx).Debug("projecthooks: removed webhook", "project", projectID)
	return nil
}

// ReconcileGroup reconciles every project in group groupID and its
// subgroups. It goes on past a project that fails, and returns all the
// errors.
func (r *Reconciler) ReconcileGroup(ctx context.Context, groupID int64) error {
	projectIDs, err := r.api.ListGroupProjects(ctx, groupID)
	if err != nil {
		return err
	}
	return r.reconcileProjects(ctx, projectIDs)
}

// ReconcileAll reconciles every project where the bot is a Developer or
// above, and every project that has a webhook from before. It goes on past
// a project that fails, and returns all the errors.
func (r *Reconciler) ReconcileAll(ctx context.Context) error {
	botProjects, err := r.api.ListBotProjects(ctx)
	if err != nil {
		return err
	}
	hookProjects, err := r.store.ListWebhookProjects(ctx)
	if err != nil {
		return err
	}

	projectIDs := slices.Concat(botProjects, hookProjects)
	slices.Sort(projectIDs)
	projectIDs = slices.Compact(projectIDs)
	return r.reconcileProjects(ctx, projectIDs)
}

// reconcileProjects reconciles each of projectIDs, and returns the errors
// of those that failed.
func (r *Reconciler) reconcileProjects(ctx context.Context, projectIDs []int64) error {
	var errs []error
	for _, id := range projectIDs {
		if err := r.ReconcileProject(ctx, id); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Run reconciles every project now, then again every interval, until ctx
// is done. The regular runs catch what no system hook event reports, such
// as a group shared with a group the bot is in.
func (r *Reconciler) Run(ctx context.Context, interval time.Duration) {
	log := logging.Get(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		log.Info("projecthooks: reconciling every project's webhook")
		if err := r.ReconcileAll(ctx); err != nil {
			log.Error("projecthooks: reconcile webhooks", "err", err)
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// makeSigningToken returns a new webhook signing token, as GitLab wants it:
// "whsec_" and a base64 32-byte key.
func makeSigningToken() string {
	key := make([]byte, 32)
	_, _ = rand.Read(key) // never fails
	return "whsec_" + base64.StdEncoding.EncodeToString(key)
}
