package baoclient

// The orchestrator's side of per-service workload secrets. Its token needs the
// orch-control policy from scripts/openbao-workload-setup.sh, which lets it
// write workload secrets but not read them.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/eghansah/orchestrator/pkg/types"
)

// wrapTTL is how long a minted credential stays usable, matching secret_id_ttl
// and the maximum the orch-control policy allows.
const wrapTTL = "300s"

const setupHint = "has scripts/openbao-workload-setup.sh been run, and the orch-control policy added to the orchestrator's identity?"

// workloadRole holds the only role parameters orch-control accepts. Numbers
// are strings on purpose: a numeric policy constraint never matches.
func workloadRole() map[string]any {
	return map[string]any{
		"token_policies":     []string{"orch-workload"},
		"secret_id_num_uses": "1",
		"secret_id_ttl":      wrapTTL,
		"token_ttl":          wrapTTL,
		"token_max_ttl":      wrapTTL,
	}
}

func workloadSecretPath(identity, name string) (string, error) {
	if !types.ValidServiceIdentity(identity) {
		return "", fmt.Errorf("invalid service identity %q", identity)
	}
	if !types.ValidSecretName(name) {
		return "", fmt.Errorf("invalid secret name %q", name)
	}
	return types.WorkloadSecretPrefix + identity + "/" + name, nil
}

func rolePath(identity string) (string, error) {
	if !types.ValidServiceIdentity(identity) {
		return "", fmt.Errorf("invalid service identity %q", identity)
	}
	return "auth/" + types.WorkloadAuthMount + "/role/" + identity, nil
}

// PutWorkloadSecret creates or replaces one of a service's secrets.
func (c *Client) PutWorkloadSecret(ctx context.Context, identity, name, value string) error {
	path, err := workloadSecretPath(identity, name)
	if err != nil {
		return err
	}
	return c.Write(ctx, path, value)
}

// DeleteWorkloadSecret removes every version of one of a service's secrets.
// Deleting one that does not exist succeeds.
func (c *Client) DeleteWorkloadSecret(ctx context.Context, identity, name string) error {
	path, err := workloadSecretPath(identity, name)
	if err != nil {
		return err
	}
	return c.Delete(ctx, path)
}

// CopyGlobalSecret gives a service the current value of a global secret.
func (c *Client) CopyGlobalSecret(ctx context.Context, globalPath, identity, name string) error {
	if !strings.HasPrefix(globalPath, types.SecretPathPrefix) {
		return fmt.Errorf("%q is not a global secret path", globalPath)
	}
	value, err := c.Read(ctx, globalPath)
	if err != nil {
		return err
	}
	return c.PutWorkloadSecret(ctx, identity, name, value)
}

// EnsureWorkloadRole creates the service's AppRole, or resets it to the
// expected parameters.
func (c *Client) EnsureWorkloadRole(ctx context.Context, identity string) error {
	path, err := rolePath(identity)
	if err != nil {
		return err
	}
	if err := c.api(ctx, http.MethodPost, path, "", workloadRole(), nil); err != nil {
		return fmt.Errorf("create role for %s (%s): %w", identity, setupHint, err)
	}
	return nil
}

// DeleteWorkloadRole removes the service's AppRole. Deleting one that does
// not exist succeeds.
func (c *Client) DeleteWorkloadRole(ctx context.Context, identity string) error {
	path, err := rolePath(identity)
	if err != nil {
		return err
	}
	return c.api(ctx, http.MethodDelete, path, "", nil, nil)
}

// WorkloadCredential mints the one-time login for a service's next start: its
// role_id and a response-wrapped secret_id. Neither may be stored or logged.
func (c *Client) WorkloadCredential(ctx context.Context, identity string) (roleID, wrapToken string, err error) {
	path, err := rolePath(identity)
	if err != nil {
		return "", "", err
	}
	var role struct {
		Data struct {
			RoleID string `json:"role_id"`
		} `json:"data"`
	}
	if err := c.api(ctx, http.MethodGet, path+"/role-id", "", nil, &role); err != nil {
		return "", "", fmt.Errorf("read role_id for %s: %w", identity, err)
	}
	var wrapped struct {
		WrapInfo struct {
			Token string `json:"token"`
		} `json:"wrap_info"`
	}
	if err := c.api(ctx, http.MethodPost, path+"/secret-id", wrapTTL, nil, &wrapped); err != nil {
		return "", "", fmt.Errorf("mint secret_id for %s: %w", identity, err)
	}
	if role.Data.RoleID == "" || wrapped.WrapInfo.Token == "" {
		return "", "", fmt.Errorf("mint credential for %s: incomplete response", identity)
	}
	return role.Data.RoleID, wrapped.WrapInfo.Token, nil
}

// CheckWorkloadAccess verifies the token can do everything workload secrets
// need. Like CheckSecretAccess it probes paths without writing anything.
func (c *Client) CheckWorkloadAccess(ctx context.Context) error {
	role := "auth/" + types.WorkloadAuthMount + "/role/capability-check"
	secret := types.WorkloadSecretPrefix + "capability-check/probe"
	for _, need := range []struct {
		path string
		caps []string
	}{
		{role, []string{"create", "update", "delete"}},
		{role + "/role-id", []string{"read"}},
		{role + "/secret-id", []string{"update"}},
		{c.mount + "/data/" + secret, []string{"create", "update"}},
		{c.mount + "/metadata/" + secret, []string{"delete"}},
	} {
		have, err := c.CapabilitiesSelf(ctx, need.path)
		if err != nil {
			return fmt.Errorf("check workload secret access: %w", err)
		}
		for _, want := range need.caps {
			if !hasCapability(have, want) {
				return fmt.Errorf("token lacks %q on %q: %s", want, need.path, setupHint)
			}
		}
	}
	return nil
}

// api performs one authenticated request. wrap, when set, asks OpenBao to
// response-wrap the reply for that long. Reply bodies of successful calls are
// never included in errors, since they can hold credentials.
func (c *Client) api(ctx context.Context, method, path, wrap string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.address+"/v1/"+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("X-Vault-Token", c.token)
	if wrap != "" {
		req.Header.Set("X-Vault-Wrap-TTL", wrap)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return c.apiError(method, resp)
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return errors.New("invalid response from OpenBao")
	}
	return nil
}
