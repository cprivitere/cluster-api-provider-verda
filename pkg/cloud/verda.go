/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package cloud

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/verda-cloud/verdacloud-sdk-go/pkg/verda"
)

// Environment variables the SDK credentials are read from.
const (
	EnvClientID     = "VERDA_CLIENT_ID"
	EnvClientSecret = "VERDA_CLIENT_SECRET"
)

// verdaClient is the SDK-backed Client implementation.
type verdaClient struct {
	sdk *verda.Client
}

var _ Client = (*verdaClient)(nil)

// NewClient builds a Client from explicit OAuth2 client credentials,
// as issued in the Verda console under Project > Keys > Cloud API
// Credentials.
func NewClient(clientID, clientSecret string) (Client, error) {
	sdk, err := verda.NewClient(
		verda.WithClientID(clientID),
		verda.WithClientSecret(clientSecret),
	)
	if err != nil {
		return nil, fmt.Errorf("creating Verda client: %w", err)
	}
	return &verdaClient{sdk: sdk}, nil
}

// NewClientFromEnv builds a Client from the VERDA_CLIENT_ID and
// VERDA_CLIENT_SECRET environment variables.
func NewClientFromEnv() (Client, error) {
	clientID, idOK := os.LookupEnv(EnvClientID)
	clientSecret, secretOK := os.LookupEnv(EnvClientSecret)
	if !idOK || clientID == "" || !secretOK || clientSecret == "" {
		return nil, fmt.Errorf("credentials not set: %s and %s must both be present", EnvClientID, EnvClientSecret)
	}
	return NewClient(clientID, clientSecret)
}

// isAuthError reports whether err is the Verda API rejecting the
// SDK's stored refresh token. The SDK renews an expired access
// token with its refresh token and never falls back to the
// client-credentials grant when the refresh is rejected, so one
// rejection poisons every later call in the process (Nov 29,
// 2026: the manager froze twice this way, once blocking a machine
// deletion). Detection matches the token endpoint's API error,
// with the SDK middleware's wrapper text as a fallback.
func isAuthError(err error) bool {
	var apiErr *verda.APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusBadRequest &&
		strings.Contains(apiErr.Message, "Refresh token") {
		return true
	}
	return err != nil && strings.Contains(err.Error(), "failed to get authentication token")
}

// withAuthRetry runs fn and, if it fails with an authentication
// error, forces a fresh client-credentials grant and retries fn
// once. The fresh grant replaces the SDK's stored token chain —
// the state a manager restart used to be required to clear.
func withAuthRetry[T any](ctx context.Context, c *verdaClient, fn func() (T, error)) (T, error) {
	v, err := fn()
	if err == nil || !isAuthError(err) {
		return v, err
	}
	if _, authErr := c.sdk.Auth.AuthenticateContext(ctx); authErr != nil {
		return v, err
	}
	return fn()
}

// withAuthRetryErr is withAuthRetry for calls returning only an error.
func withAuthRetryErr(ctx context.Context, c *verdaClient, fn func() error) error {
	_, err := withAuthRetry(ctx, c, func() (struct{}, error) {
		return struct{}{}, fn()
	})
	return err
}

func (c *verdaClient) CreateInstance(ctx context.Context, req verda.CreateInstanceRequest) (*verda.Instance, error) {
	return withAuthRetry(ctx, c, func() (*verda.Instance, error) {
		return c.sdk.Instances.Create(ctx, req)
	})
}

// isNotFoundError reports whether err is a Verda API 404.
func isNotFoundError(err error) bool {
	var apiErr *verda.APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}

func (c *verdaClient) GetInstance(ctx context.Context, id string) (*verda.Instance, error) {
	inst, err := withAuthRetry(ctx, c, func() (*verda.Instance, error) {
		return c.sdk.Instances.GetByID(ctx, id)
	})
	if err != nil {
		if isNotFoundError(err) {
			return nil, fmt.Errorf("%w: instance %s", ErrNotFound, id)
		}
		return nil, err
	}
	return inst, nil
}

func (c *verdaClient) ListInstances(ctx context.Context, opts *verda.ListInstancesOptions) ([]verda.Instance, error) {
	return withAuthRetry(ctx, c, func() ([]verda.Instance, error) {
		return c.sdk.Instances.List(ctx, opts)
	})
}

func (c *verdaClient) FindInstancesByTags(ctx context.Context, tags map[string]string) ([]verda.Instance, error) {
	return withAuthRetry(ctx, c, func() ([]verda.Instance, error) {
		return c.sdk.Instances.List(ctx, &verda.ListInstancesOptions{Tags: TagFilters(tags)})
	})
}

// The delete action's volume semantics, per the source of record —
// Verda's OpenAPI spec (https://api.verda.com/v1/openapi.json,
// PerformInstanceActionPublicDto): volume_ids is "Volume IDs to
// delete. Specify empty array to indicate no volumes should be
// deleted", and delete_permanently applies to the volumes being
// deleted. The SDK's InstanceActionRequest comment spells out the
// tri-state: nil omits the field (API default: OS volume deleted,
// rest detached), an empty slice deletes no volume, a slice with
// IDs deletes those volumes. Verda's Terraform provider
// (deleteVolumePolicy) implements the same reading and never
// enumerates the OS volume — naming it in the list failed live with
// "Volume ID doesn't exist" (Nov 26, 2026). So: the OS volume is
// governed by the flag and the nil default, never by enumeration.
func (c *verdaClient) DeleteInstance(ctx context.Context, id string) error {
	return withAuthRetryErr(ctx, c, func() error {
		return c.sdk.Instances.Delete(ctx, []string{id}, []string{}, false)
	})
}

func (c *verdaClient) DeleteInstanceWithVolumes(ctx context.Context, id string) error {
	inst, err := c.GetInstance(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	// Data volumes attached to the instance, for the sweep below.
	// The OS volume is deliberately not in this list: the delete
	// action handles it through deletePermanently.
	dataVolumeIDs := make([]string, 0, len(inst.VolumeIDs))
	for _, volumeID := range inst.VolumeIDs {
		if inst.OSVolumeID == nil || volumeID != *inst.OSVolumeID {
			dataVolumeIDs = append(dataVolumeIDs, volumeID)
		}
	}

	// Delete the instance: with a nil volume list the API deletes
	// the OS volume permanently and detaches the data volumes.
	if err := withAuthRetryErr(ctx, c, func() error {
		return c.sdk.Instances.Delete(ctx, []string{id}, nil, true)
	}); err != nil {
		// Verify the end state before believing the failure: if
		// the instance is still there, the error is real.
		if _, getErr := c.GetInstance(ctx, id); !errors.Is(getErr, ErrNotFound) {
			return err
		}
	}
	// Sweep the now-detached data volumes, tolerating ones that are
	// already gone.
	for _, volumeID := range dataVolumeIDs {
		volErr := withAuthRetryErr(ctx, c, func() error {
			return c.sdk.Volumes.DeleteVolume(ctx, volumeID, true)
		})
		if volErr != nil && !isNotFoundError(volErr) {
			return fmt.Errorf("deleting volume %s: %w", volumeID, volErr)
		}
	}
	return nil
}

func (c *verdaClient) CreateStartupScript(ctx context.Context, name, script string) (*verda.StartupScript, error) {
	return withAuthRetry(ctx, c, func() (*verda.StartupScript, error) {
		return c.sdk.StartupScripts.AddStartupScript(ctx, &verda.CreateStartupScriptRequest{Name: name, Script: script})
	})
}

func (c *verdaClient) GetStartupScript(ctx context.Context, id string) (*verda.StartupScript, error) {
	return withAuthRetry(ctx, c, func() (*verda.StartupScript, error) {
		return c.sdk.StartupScripts.GetStartupScriptByID(ctx, id)
	})
}

func (c *verdaClient) DeleteStartupScript(ctx context.Context, id string) error {
	return withAuthRetryErr(ctx, c, func() error {
		return c.sdk.StartupScripts.DeleteStartupScript(ctx, id)
	})
}

func (c *verdaClient) ListPrivateNetworks(ctx context.Context) ([]verda.PrivateNetwork, error) {
	return withAuthRetry(ctx, c, func() ([]verda.PrivateNetwork, error) {
		return c.sdk.PrivateNetworks.Get(ctx)
	})
}

func (c *verdaClient) CreatePrivateNetwork(
	ctx context.Context, req verda.CreatePrivateNetworkRequest,
) (*verda.PrivateNetwork, error) {
	return withAuthRetry(ctx, c, func() (*verda.PrivateNetwork, error) {
		return c.sdk.PrivateNetworks.Create(ctx, req)
	})
}

func (c *verdaClient) DeletePrivateNetwork(ctx context.Context, id string) error {
	if err := withAuthRetryErr(ctx, c, func() error {
		return c.sdk.PrivateNetworks.Delete(ctx, id)
	}); err != nil {
		if isNotFoundError(err) {
			return fmt.Errorf("%w: private network %s", ErrNotFound, id)
		}
		return err
	}
	return nil
}

func (c *verdaClient) ListSubnets(ctx context.Context, networkID string) ([]verda.Subnet, error) {
	return withAuthRetry(ctx, c, func() ([]verda.Subnet, error) {
		return c.sdk.PrivateNetworks.GetSubnets(ctx, networkID)
	})
}

func (c *verdaClient) CreateSubnet(
	ctx context.Context, networkID string, req verda.CreateSubnetRequest,
) (*verda.Subnet, error) {
	return withAuthRetry(ctx, c, func() (*verda.Subnet, error) {
		return c.sdk.PrivateNetworks.CreateSubnet(ctx, networkID, req)
	})
}

func (c *verdaClient) DeleteSubnet(ctx context.Context, networkID, subnetID string) error {
	if err := withAuthRetryErr(ctx, c, func() error {
		return c.sdk.PrivateNetworks.DeleteSubnet(ctx, networkID, subnetID)
	}); err != nil {
		if isNotFoundError(err) {
			return fmt.Errorf("%w: subnet %s", ErrNotFound, subnetID)
		}
		return err
	}
	return nil
}
