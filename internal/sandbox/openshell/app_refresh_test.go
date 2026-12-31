package openshell

import (
	"context"
	"errors"
	"testing"
	"time"

	v1 "github.com/ai-openshell/sdk-go/openshell/v1"
	"github.com/ai-openshell/sdk-go/openshell/v1/types"
	"github.com/stretchr/testify/require"

	"github.com/wolfeidau/durable/internal/githost/github"
	"github.com/wolfeidau/durable/internal/sandbox"
)

// fakeAppRefresh adds credential refresh, which the fake client leaves unimplemented, to the recording client.
type fakeAppRefresh struct {
	*recorder
	configs    map[string]*v1.RefreshConfig
	statuses   map[string][]*v1.RefreshStatus
	configures int
	rotates    int
	rotateErr  error
	rotateResp *v1.RefreshStatus
}

func newFakeAppRefresh() *fakeAppRefresh {
	return &fakeAppRefresh{
		recorder: newRecorder(),
		configs:  map[string]*v1.RefreshConfig{},
		statuses: map[string][]*v1.RefreshStatus{},
	}
}

func (f *fakeAppRefresh) Providers() v1.ProviderInterface {
	return appProviders{ProviderInterface: f.recorder.Providers(), f: f}
}

type appProviders struct {
	v1.ProviderInterface
	f *fakeAppRefresh
}

func (p appProviders) Refresh() v1.RefreshInterface { return appRefresh{f: p.f} }

type appRefresh struct {
	v1.RefreshInterface
	f *fakeAppRefresh
}

func (r appRefresh) GetStatus(_ context.Context, ws, provider, key string) ([]*v1.RefreshStatus, error) {
	return r.f.statuses[ws+"/"+provider+"/"+key], nil
}

func (r appRefresh) Configure(_ context.Context, ws string, cfg *v1.RefreshConfig) (*v1.RefreshStatus, error) {
	r.f.configures++
	key := ws + "/" + cfg.Provider + "/" + cfg.CredentialKey
	r.f.configs[key] = cfg
	st := &v1.RefreshStatus{
		Provider:      cfg.Provider,
		CredentialKey: cfg.CredentialKey,
		Strategy:      cfg.Strategy,
		Status:        "pending",
	}
	r.f.statuses[key] = []*v1.RefreshStatus{st}
	return st, nil
}

func (r appRefresh) Rotate(_ context.Context, ws, provider, credKey string) (*v1.RefreshStatus, error) {
	r.f.rotates++
	if r.f.rotateErr != nil {
		return nil, r.f.rotateErr
	}
	key := ws + "/" + provider + "/" + credKey
	st := r.f.rotateResp
	if st == nil {
		st = &v1.RefreshStatus{
			Provider:      provider,
			CredentialKey: credKey,
			Strategy:      v1.RefreshStrategyGitHubAppInstallation,
			Status:        "active",
			ExpiresAt:     time.Now().Add(time.Hour),
		}
	}
	r.f.statuses[key] = []*v1.RefreshStatus{st}
	return st, nil
}

func appRepoAccess(t *testing.T) sandbox.GitAccess {
	t.Helper()
	h := github.New("")
	repo, err := h.ParseRepo("github.com/octo/hello")
	require.NoError(t, err)
	return h.AppAccess(repo, github.AppRepoScope{InstallationID: 42, RepositoryID: 123456, Permissions: map[string]string{"contents": "write", "metadata": "read"}})
}

func newAppLauncher(rpc *fakeAppRefresh, creds *AppCredentials) *Launcher {
	l := newWithClient(rpc, "", nil)
	if creds != nil {
		l.apps = map[string]func(context.Context) (AppCredentials, error){
			"github": func(context.Context) (AppCredentials, error) { return *creds, nil },
		}
	}
	return l
}

func TestCreateWithGitHubAppConfiguresProfileProviderAndRefresh(t *testing.T) {
	rpc := newFakeAppRefresh()
	fc := rpc.Client
	creds := AppCredentials{ClientID: "Iv23liTEST", PrivateKey: "PEM-ONE"}
	l := newAppLauncher(rpc, &creds)
	access := appRepoAccess(t)
	spec := sandbox.Spec{Name: "dt-a", Image: "img", Token: "wt", Git: []sandbox.GitAccess{access}}

	require.NoError(t, l.Create(t.Context(), spec))

	sb, err := fc.Sandboxes().Get(t.Context(), "default", "dt-a")
	require.NoError(t, err)
	require.Equal(t, []string{access.Provider}, sb.Spec.Providers)
	require.Equal(t, &types.NetworkCredentialBinding{Provider: access.Provider}, sb.Spec.Policy.NetworkPolicies["durable-git"].Endpoints[0].CredentialBinding)

	prov, err := fc.Providers().Get(t.Context(), "default", access.Provider)
	require.NoError(t, err)
	require.Equal(t, github.AppProfile, prov.Type)
	require.Empty(t, prov.Spec.Credentials, "runtime-credentials provider must hold no static credentials")
	require.NotEmpty(t, prov.Annotations[refreshHashAnnotation])

	require.Equal(t, 1, rpc.imports)
	require.Equal(t, 1, rpc.configures)
	require.Equal(t, 1, rpc.rotates)
	cfg := rpc.configs["default/"+access.Provider+"/GITHUB_TOKEN"]
	require.Equal(t, v1.RefreshStrategyGitHubAppInstallation, cfg.Strategy)
	require.Equal(t, []string{"private_key"}, cfg.SecretMaterialKeys)
	require.Equal(t, "Iv23liTEST", cfg.Material["client_id"])
	require.Equal(t, "42", cfg.Material["installation_id"])
	require.Equal(t, "PEM-ONE", cfg.Material["private_key"])
	require.Equal(t, "[123456]", cfg.Material["repository_ids"])
	require.JSONEq(t, `{"contents":"write","metadata":"read"}`, cfg.Material["permissions"])

	// Second Ensure on same launcher skips reconfiguration.
	require.NoError(t, l.Ensure(t.Context(), spec))
	require.Equal(t, 1, rpc.configures)
	require.Equal(t, 1, rpc.rotates)

	// Fresh launcher (server restart) with unchanged key and healthy gateway status skips reconfiguration so active tokens stay valid.
	l2 := newAppLauncher(rpc, &creds)
	require.NoError(t, l2.Ensure(t.Context(), spec))
	require.Equal(t, 1, rpc.imports)
	require.Equal(t, 1, rpc.configures)
	require.Equal(t, 1, rpc.rotates)

	// Rotated key triggers reconfigure + immediate rotate.
	creds.PrivateKey = "PEM-TWO"
	require.NoError(t, l2.Ensure(t.Context(), spec))
	require.Equal(t, 2, rpc.configures)
	require.Equal(t, 2, rpc.rotates)
	require.Equal(t, "PEM-TWO", rpc.configs["default/"+access.Provider+"/GITHUB_TOKEN"].Material["private_key"])

	// Unhealthy gateway status forces reconfigure even with unchanged key on a fresh launcher.
	rpc.statuses["default/"+access.Provider+"/GITHUB_TOKEN"] = []*v1.RefreshStatus{{
		Provider: access.Provider, CredentialKey: "GITHUB_TOKEN",
		Strategy:    v1.RefreshStrategyGitHubAppInstallation,
		LastError:   "expired",
		FailureCode: "github_auth_failed",
	}}
	require.NoError(t, newAppLauncher(rpc, &creds).Ensure(t.Context(), spec))
	require.Equal(t, 3, rpc.configures)
	require.Equal(t, 3, rpc.rotates)
}

func TestGitHubAppStaleProfileIsUpdated(t *testing.T) {
	rpc := newFakeAppRefresh()
	rpc.profiles["default/"+github.AppProfile] = types.ProviderProfile{
		ID: github.AppProfile, ResourceVersion: 3,
		Credentials: []types.ProfileCredential{{Name: "GITHUB_TOKEN", AuthStyle: "basic"}},
	}
	creds := AppCredentials{ClientID: "Iv23liTEST", PrivateKey: "PEM"}
	access := appRepoAccess(t)

	require.NoError(t, newAppLauncher(rpc, &creds).Create(t.Context(), sandbox.Spec{Name: "dt-a", Image: "img", Token: "wt", Git: []sandbox.GitAccess{access}}))
	require.Zero(t, rpc.imports)
	require.Equal(t, 1, rpc.updates)
	require.Equal(t, uint64(4), rpc.profiles["default/"+github.AppProfile].ResourceVersion)
}

func TestGitHubAppFailuresCreateNothing(t *testing.T) {
	access := appRepoAccess(t)
	spec := sandbox.Spec{Name: "dt-a", Image: "img", Token: "wt", Git: []sandbox.GitAccess{access}}

	t.Run("missing app config", func(t *testing.T) {
		rpc := newFakeAppRefresh()
		fc := rpc.Client
		err := newAppLauncher(rpc, nil).Create(t.Context(), spec)
		require.ErrorContains(t, err, "no github app is configured")
		require.False(t, IsUnavailable(err))
		_, perr := fc.Sandboxes().Get(t.Context(), "default", "dt-a")
		require.Error(t, perr)
	})

	t.Run("rotate error", func(t *testing.T) {
		rpc := newFakeAppRefresh()
		fc := rpc.Client
		rpc.rotateErr = errors.New("github 401")
		creds := AppCredentials{ClientID: "Iv23liTEST", PrivateKey: "PEM"}
		err := newAppLauncher(rpc, &creds).Create(t.Context(), spec)
		require.ErrorContains(t, err, "github 401")
		_, perr := fc.Sandboxes().Get(t.Context(), "default", "dt-a")
		require.Error(t, perr)
	})

	t.Run("rotate failure status", func(t *testing.T) {
		rpc := newFakeAppRefresh()
		fc := rpc.Client
		rpc.rotateResp = &v1.RefreshStatus{
			LastError:   "bad permissions",
			FailureCode: "github_scope_rejected",
		}
		creds := AppCredentials{ClientID: "Iv23liTEST", PrivateKey: "PEM"}
		err := newAppLauncher(rpc, &creds).Create(t.Context(), spec)
		require.ErrorContains(t, err, "github_scope_rejected")
		_, perr := fc.Sandboxes().Get(t.Context(), "default", "dt-a")
		require.Error(t, perr)
	})
}

func TestSyncAppProviderRestartFastPath(t *testing.T) {
	creds := AppCredentials{ClientID: "Iv23liTEST", PrivateKey: "PEM-ONE"}
	access := appRepoAccess(t)
	spec := sandbox.Spec{Name: "dt-a", Image: "img", Token: "wt", Git: []sandbox.GitAccess{access}}

	setup := func(t *testing.T, status *v1.RefreshStatus, overrideHash string) *fakeAppRefresh {
		t.Helper()
		rpc := newFakeAppRefresh()
		fc := rpc.Client
		// Seed initial state through a first launcher, then reset counters to test a brand-new launcher (empty synced map).
		require.NoError(t, newAppLauncher(rpc, &creds).Create(t.Context(), spec))
		rpc.configures, rpc.rotates = 0, 0
		if overrideHash != "" {
			prov, err := fc.Providers().Get(t.Context(), "default", access.Provider)
			require.NoError(t, err)
			prov.Annotations[refreshHashAnnotation] = overrideHash
			_, err = fc.Providers().Update(t.Context(), "default", prov)
			require.NoError(t, err)
		}
		if status != nil {
			rpc.statuses["default/"+access.Provider+"/GITHUB_TOKEN"] = []*v1.RefreshStatus{status}
		}
		return rpc
	}

	t.Run("matching hash and healthy status skips reconfigure", func(t *testing.T) {
		rpc := setup(t, nil, "")
		require.NoError(t, newAppLauncher(rpc, &creds).Ensure(t.Context(), spec))
		require.Zero(t, rpc.configures)
		require.Zero(t, rpc.rotates)
	})

	t.Run("expired token reconfigures", func(t *testing.T) {
		rpc := setup(t, &v1.RefreshStatus{
			Provider: access.Provider, CredentialKey: "GITHUB_TOKEN",
			Strategy:  v1.RefreshStrategyGitHubAppInstallation,
			ExpiresAt: time.Now().Add(-time.Minute),
		}, "")
		require.NoError(t, newAppLauncher(rpc, &creds).Ensure(t.Context(), spec))
		require.Equal(t, 1, rpc.configures)
		require.Equal(t, 1, rpc.rotates)
	})

	t.Run("mismatched annotation reconfigures", func(t *testing.T) {
		rpc := setup(t, nil, "stale-hash")
		require.NoError(t, newAppLauncher(rpc, &creds).Ensure(t.Context(), spec))
		require.Equal(t, 1, rpc.configures)
		require.Equal(t, 1, rpc.rotates)
	})
}

func TestIsRefreshHealthy(t *testing.T) {
	future := time.Now().Add(time.Hour)
	past := time.Now().Add(-time.Minute)
	ghStrategy := v1.RefreshStrategyGitHubAppInstallation

	tests := map[string]struct {
		statuses []*v1.RefreshStatus
		want     bool
	}{
		"empty":          {nil, false},
		"healthy":        {[]*v1.RefreshStatus{{CredentialKey: "GITHUB_TOKEN", Strategy: ghStrategy, ExpiresAt: future}}, true},
		"wrong key":      {[]*v1.RefreshStatus{{CredentialKey: "GH_TOKEN", Strategy: ghStrategy, ExpiresAt: future}}, false},
		"wrong strategy": {[]*v1.RefreshStatus{{CredentialKey: "GITHUB_TOKEN", Strategy: v1.RefreshStrategyStatic, ExpiresAt: future}}, false},
		"nil expiry":     {[]*v1.RefreshStatus{{CredentialKey: "GITHUB_TOKEN", Strategy: ghStrategy}}, false},
		"expired":        {[]*v1.RefreshStatus{{CredentialKey: "GITHUB_TOKEN", Strategy: ghStrategy, ExpiresAt: past}}, false},
		"last error":     {[]*v1.RefreshStatus{{CredentialKey: "GITHUB_TOKEN", Strategy: ghStrategy, ExpiresAt: future, LastError: "boom"}}, false},
		"failure code":   {[]*v1.RefreshStatus{{CredentialKey: "GITHUB_TOKEN", Strategy: ghStrategy, ExpiresAt: future, FailureCode: "github_auth_failed"}}, false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, isRefreshHealthy(tc.statuses, "GITHUB_TOKEN"))
		})
	}
}
