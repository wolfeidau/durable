package openshell

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	v1 "github.com/ai-openshell/sdk-go/openshell/v1"
	"github.com/ai-openshell/sdk-go/openshell/v1/types"

	"github.com/wolfeidau/durable/internal/githost/github"
	"github.com/wolfeidau/durable/internal/sandbox"
)

const (
	refreshHashAnnotation = "durable.dev/refresh-hash"
	appRefreshBefore      = 5 * time.Minute
	appMaxLifetime        = time.Hour
)

// AppCredentials holds the GitHub App credentials passed to OpenShell's gateway-managed refresh.
type AppCredentials struct {
	ClientID   string
	PrivateKey string
}

func appProfileItem(g sandbox.GitAccess, tokenURL string) types.ProfileImportItem {
	if tokenURL == "" {
		tokenURL = github.DefaultAppTokenURL
	}
	return types.ProfileImportItem{
		Source: "durable",
		Profile: types.ProviderProfile{
			ID:          g.ProfileID,
			DisplayName: "durable " + g.Kind + " app",
			Category:    types.ProfileCategorySourceControl,
			Credentials: []types.ProfileCredential{{
				Name:       g.CredentialEnv,
				EnvVars:    []string{g.CredentialEnv},
				Required:   true,
				AuthStyle:  "bearer",
				HeaderName: "authorization",
				Refresh: &types.ProfileCredentialRefresh{
					Strategy:      v1.RefreshStrategyGitHubAppInstallation,
					TokenURL:      tokenURL,
					RefreshBefore: profileDuration(appRefreshBefore),
					MaxLifetime:   profileDuration(appMaxLifetime),
					Material: []types.ProfileCredentialRefreshMaterial{
						{Name: "client_id", Description: "GitHub App client ID used as JWT issuer", Required: true},
						{Name: "installation_id", Description: "Positive GitHub App installation ID", Required: true},
						{Name: "private_key", Description: "GitHub App RSA PEM private key", Required: true, Secret: true},
						{Name: "repository_ids", Description: "JSON array of positive repository IDs", Required: true},
						{Name: "permissions", Description: "JSON object of GitHub permission names and levels", Required: true},
					},
				},
			}},
		},
	}
}

func profileDuration(d time.Duration) *types.ProfileDuration {
	return &types.ProfileDuration{Seconds: int64(d / time.Second), Nanos: int32(d % time.Second)}
}

func isRefreshHealthy(statuses []*v1.RefreshStatus, credentialKey string) bool {
	for _, s := range statuses {
		if s.CredentialKey != credentialKey {
			continue
		}
		if s.Strategy != v1.RefreshStrategyGitHubAppInstallation {
			continue
		}
		if s.LastError != "" || s.FailureCode != "" {
			return false
		}
		if s.ExpiresAt.After(time.Now()) {
			return true
		}
	}
	return false
}

// syncAppProvider configures gateway-managed GitHub App token refresh for g and mints immediately on first setup or change.
func (l *Launcher) syncAppProvider(ctx context.Context, g sandbox.GitAccess) error {
	appFn := l.apps[g.Kind]
	if appFn == nil {
		return fmt.Errorf("no %s app is configured for this server", g.Kind)
	}
	if g.InstallationID <= 0 || g.RepositoryID <= 0 || len(g.Permissions) == 0 {
		return fmt.Errorf("incomplete %s app scope for provider %q", g.Kind, g.Provider)
	}
	if err := l.ensureProfile(ctx, g.Kind+" app", " (requires OpenShell gateway >= v0.1.10)", appProfileItem(g, l.appTokenURL)); err != nil {
		return err
	}
	appCreds, err := appFn(ctx)
	if err != nil {
		return fmt.Errorf("failed to get %s app credentials: %w", g.Kind, err)
	}
	repoIDsJSON := fmt.Sprintf("[%d]", g.RepositoryID)
	permsJSON, err := json.Marshal(g.Permissions)
	if err != nil {
		return fmt.Errorf("failed to encode %s app permissions: %w", g.Kind, err)
	}
	sum := appMaterialHash(appCreds, g.InstallationID, repoIDsJSON, permsJSON, l.appTokenURL)
	if last, ok := l.synced[g.Provider]; ok && last == sum {
		return nil
	}
	hexSum := hex.EncodeToString(sum[:])

	// Reconfiguring withdraws active handles immediately, so after a server restart skip it when the gateway already holds the same healthy config.
	if l.isAppProviderHealthy(ctx, g, hexSum) {
		l.synced[g.Provider] = sum
		return nil
	}

	_, err = l.c.Providers().Ensure(ctx, l.ws, &types.Provider{
		Name:        g.Provider,
		Type:        g.ProfileID,
		Annotations: map[string]string{refreshHashAnnotation: hexSum},
		Spec:        types.ProviderSpec{ProfileWorkspace: l.ws},
	})
	if err != nil {
		return fmt.Errorf("failed to set %s app provider: %w", g.Kind, err)
	}
	_, err = l.c.Providers().Refresh().Configure(ctx, l.ws, &v1.RefreshConfig{
		Provider:      g.Provider,
		CredentialKey: g.CredentialEnv,
		Strategy:      v1.RefreshStrategyGitHubAppInstallation,
		Material: map[string]string{
			"client_id":       appCreds.ClientID,
			"installation_id": strconv.FormatInt(g.InstallationID, 10),
			"private_key":     appCreds.PrivateKey,
			"repository_ids":  repoIDsJSON,
			"permissions":     string(permsJSON),
		},
		SecretMaterialKeys: []string{"private_key"},
	})
	if err != nil {
		return fmt.Errorf("failed to configure %s app refresh (requires OpenShell gateway >= v0.1.10): %w", g.Kind, err)
	}
	st, err := l.c.Providers().Refresh().Rotate(ctx, l.ws, g.Provider, g.CredentialEnv)
	if err != nil {
		return fmt.Errorf("failed to mint %s app installation token: %w", g.Kind, err)
	}
	if st != nil && (st.LastError != "" || st.FailureCode != "") {
		return fmt.Errorf("failed to mint %s app installation token: %s (%s)", g.Kind, st.LastError, st.FailureCode)
	}
	l.synced[g.Provider] = sum
	return nil
}

func appMaterialHash(creds AppCredentials, installationID int64, repoIDsJSON string, permsJSON []byte, tokenURL string) [sha256.Size]byte {
	return sha256.Sum256(fmt.Appendf(nil, "%s\x00%d\x00%s\x00%s\x00%s\x00%s",
		creds.ClientID, installationID, creds.PrivateKey, repoIDsJSON, permsJSON, tokenURL))
}

func (l *Launcher) isAppProviderHealthy(ctx context.Context, g sandbox.GitAccess, hexSum string) bool {
	existing, err := l.c.Providers().Get(ctx, l.ws, g.Provider)
	if err != nil || existing.Type != g.ProfileID || existing.Annotations[refreshHashAnnotation] != hexSum {
		return false
	}
	statuses, err := l.c.Providers().Refresh().GetStatus(ctx, l.ws, g.Provider, g.CredentialEnv)
	return err == nil && isRefreshHealthy(statuses, g.CredentialEnv)
}
