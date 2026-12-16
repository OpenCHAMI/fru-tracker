// SPDX-FileCopyrightText: 2026 OpenCHAMI Contributors
//
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	_ "github.com/mattn/go-sqlite3"
	"github.com/openchami/fabrica/pkg/fabrica"
	v1 "github.com/openchami/fru-tracker/apis/example.fabrica.dev/v1"
	"github.com/openchami/fru-tracker/internal/storage"
	"github.com/openchami/fru-tracker/internal/storage/ent/enttest"
	fabricaclient "github.com/openchami/fru-tracker/pkg/client"
	"github.com/openchami/tokensmith/pkg/keys"
	"github.com/openchami/tokensmith/pkg/token"
	"github.com/rs/zerolog"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var registerTestResourcePrefixes = sync.OnceValue(registerResourcePrefixes)

func TestAuthenticationIsOptIn(t *testing.T) {
	flag := serveCmd.Flags().Lookup("auth-enabled")
	require.NotNil(t, flag)
	assert.Equal(t, "false", flag.DefValue)
}

func TestAuthenticationConfiguration(t *testing.T) {
	for _, test := range []struct {
		name string
		yaml string
		args []string
		want bool
	}{
		{name: "default"},
		{name: "config", yaml: "auth_enabled: true", want: true},
		{name: "flag", args: []string{"--auth-enabled"}, want: true},
		{name: "flag overrides config", yaml: "auth_enabled: true", args: []string{"--auth-enabled=false"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
			registerServiceFeatureFlags(flags)
			require.NoError(t, flags.Parse(test.args))
			settings := viper.New()
			require.NoError(t, bindFeatureFlags(settings, flags))
			settings.SetConfigType("yaml")
			require.NoError(t, settings.ReadConfig(strings.NewReader(test.yaml)))
			config := DefaultConfig()
			require.NoError(t, settings.Unmarshal(config))
			assert.Equal(t, test.want, config.AuthEnabled)
		})
	}
}

func TestAuthenticationConfigurationJWKSAndUnsupportedOptions(t *testing.T) {
	t.Setenv("TOKENSMITH_JWKS_URL", "")
	settings := viper.New()
	settings.Set("jwks_url", "https://example.test/jwks")
	config := DefaultConfig()
	config.AuthEnabled = true
	require.NoError(t, configureAuthentication(settings, config))
	assert.Equal(t, "https://example.test/jwks", os.Getenv("TOKENSMITH_JWKS_URL"))
	settings.Set("jwt_audience", "fru-tracker")
	require.ErrorContains(t, configureAuthentication(settings, config), "jwt_audience")
}

func TestAuthenticationEnvironmentConfiguration(t *testing.T) {
	t.Setenv("FRU_TRACKER_AUTH_ENABLED", "true")
	t.Setenv("TOKENSMITH_JWKS_URL", "https://example.test/jwks")
	flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
	registerServiceFeatureFlags(flags)
	settings := viper.New()
	require.NoError(t, bindFeatureFlags(settings, flags))
	settings.SetEnvPrefix("FRU_TRACKER")
	settings.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
	settings.AutomaticEnv()
	config := DefaultConfig()
	require.NoError(t, settings.Unmarshal(config))
	assert.True(t, config.AuthEnabled)
	require.NoError(t, configureAuthentication(settings, config))
}

func TestAuthenticatedRoutesAndReconciliation(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	keyID, err := keys.RFC7638Thumbprint(&key.PublicKey)
	require.NoError(t, err)
	jwks, err := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kty": "RSA", "use": "sig", "alg": "RS256", "kid": keyID,
		"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	}}})
	require.NoError(t, err)
	jwksServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write(jwks)
	}))
	t.Cleanup(jwksServer.Close)
	t.Setenv("TOKENSMITH_JWKS_URL", jwksServer.URL)
	t.Setenv("TOKENSMITH_AUTHZ_MODE", "off")

	config := DefaultConfig()
	config.DatabaseURL = "file:" + filepath.Join(t.TempDir(), "auth.db") + "?_fk=1"
	config.AuthEnabled = true
	config.Debug = true
	require.NoError(t, registerTestResourcePrefixes())
	features, err := loadGeneratedFeatures(context.Background(), config)
	require.NoError(t, err)
	t.Cleanup(features.Close)
	router := newRouter(config, features)
	publicRoutes := map[string]bool{
		"GET /health": true, "GET /service/status": true,
		"GET /.well-known/api-catalog": true, "HEAD /.well-known/api-catalog": true,
		"GET /openapi.json": true, "GET /docs": true, "OPTIONS /*": true,
	}
	protectedRoutes := 0
	require.NoError(t, chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		route = strings.TrimSuffix(route, "/")
		if route == "" {
			route = "/"
		}
		if publicRoutes[method+" "+route] {
			return nil
		}
		path := strings.ReplaceAll(route, "{uid}", "test")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(method, path, nil))
		assert.Equal(t, http.StatusUnauthorized, response.Code, "%s %s", method, route)
		protectedRoutes++
		return nil
	}))
	assert.Positive(t, protectedRoutes)

	makeToken := func(expires time.Time, signingKey *rsa.PrivateKey) string {
		claims := &token.TSClaims{
			RegisteredClaims: jwt.RegisteredClaims{
				Issuer: "test-issuer", Subject: "operator", Audience: []string{"fru-tracker"},
				ExpiresAt: jwt.NewNumericDate(expires), NotBefore: jwt.NewNumericDate(time.Now().Add(-2 * time.Hour)),
				IssuedAt: jwt.NewNumericDate(time.Now().Add(-2 * time.Hour)),
			},
			AuthLevel: "IAL2", AuthFactors: 2, AuthMethods: []string{"password", "mfa"},
			SessionID: "test-session", SessionExp: expires.Unix(), AuthEvents: []string{"login"},
		}
		unsigned := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
		unsigned.Header["kid"] = keyID
		signed, signErr := unsigned.SignedString(signingKey)
		require.NoError(t, signErr)
		return signed
	}
	validToken := makeToken(time.Now().Add(time.Hour), key)
	otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	for _, test := range []struct {
		name  string
		token string
		want  int
	}{
		{name: "missing", want: http.StatusUnauthorized},
		{name: "malformed", token: "invalid", want: http.StatusUnauthorized},
		{name: "wrong key", token: makeToken(time.Now().Add(time.Hour), otherKey), want: http.StatusUnauthorized},
		{name: "expired", token: makeToken(time.Now().Add(-time.Hour), key), want: http.StatusUnauthorized},
		{name: "valid", token: validToken, want: http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/devices", nil)
			if test.token != "" {
				request.Header.Set("Authorization", "Bearer "+test.token)
			}
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			assert.Equal(t, test.want, response.Code, response.Body.String())
		})
	}
	for _, path := range []string{"/health", "/service/status", "/.well-known/api-catalog", "/openapi.json", "/docs"} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		assert.Equal(t, http.StatusOK, response.Code, path)
	}

	request := httptest.NewRequest(http.MethodPost, "/discoverysnapshots", strings.NewReader(`{"metadata":{"name":"authenticated-snapshot"},"spec":{"rawData":[{"deviceType":"Node","serialNumber":"auth-node"}]}}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+validToken)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	require.Equal(t, http.StatusCreated, response.Code, response.Body.String())
	require.Eventually(t, func() bool {
		devices, listErr := storage.LoadAllDevices(context.Background())
		return listErr == nil && len(devices) == 1 && devices[0].Spec.SerialNumber == "auth-node"
	}, 10*time.Second, 50*time.Millisecond)
}

func TestAuthenticationRequiresJWKS(t *testing.T) {
	t.Setenv("TOKENSMITH_JWKS_URL", "")
	config := DefaultConfig()
	config.AuthEnabled = true
	_, _, err := initializeAuthMiddleware(config)
	require.ErrorContains(t, err, "TOKENSMITH_JWKS_URL")
}

func TestAuthenticationDisabledLeavesRoutesOpen(t *testing.T) {
	config := DefaultConfig()
	config.DatabaseURL = "file:" + filepath.Join(t.TempDir(), "noauth.db") + "?_fk=1"
	config.ReconcileEnabled = false
	features, err := loadGeneratedFeatures(context.Background(), config)
	require.NoError(t, err)
	t.Cleanup(features.Close)
	response := httptest.NewRecorder()
	newRouter(config, features).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/devices", nil))
	assert.Equal(t, http.StatusOK, response.Code, response.Body.String())
}

func TestDiscoverySnapshotIntegration(t *testing.T) {
	// 1. Setup in-memory Ent storage for the test
	client := enttest.Open(t, "sqlite3", "file:ent?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() {
		require.NoError(t, client.Close())
	})
	storage.SetEntClient(client)

	// 2. Register resource prefixes (required for CreateDiscoverySnapshot)
	err := registerTestResourcePrefixes()
	require.NoError(t, err)

	// 3. Setup router and routes
	r := chi.NewRouter()
	RegisterGeneratedRoutes(r)

	// 4. Prepare the payload with at least one Node, one CPU, and one DIMM
	// Looking at apis/example.fabrica.dev/v1/device_types.go and reconcilers
	// DiscoverySnapshotSpec.RawData is expected to be a list of DeviceSpec

	nodeSerial := "node-001"
	cpuSerial := "cpu-001"
	dimmSerial := "dimm-001"

	payload := []v1.DeviceSpec{
		{
			DeviceType:   "Node",
			Manufacturer: "Dell",
			SerialNumber: nodeSerial,
			Properties: map[string]json.RawMessage{
				"model": json.RawMessage(`"PowerEdge R640"`),
			},
		},
		{
			DeviceType:         "CPU",
			Manufacturer:       "Intel",
			SerialNumber:       cpuSerial,
			ParentSerialNumber: nodeSerial,
			Properties: map[string]json.RawMessage{
				"model": json.RawMessage(`"Xeon Gold 6130"`),
			},
		},
		{
			DeviceType:         "DIMM",
			Manufacturer:       "Samsung",
			SerialNumber:       dimmSerial,
			ParentSerialNumber: nodeSerial,
			Properties: map[string]json.RawMessage{
				"model": json.RawMessage(`"32GB DDR4 2666MHz"`),
			},
		},
	}

	rawData, err := json.Marshal(payload)
	require.NoError(t, err)

	createReq := CreateDiscoverySnapshotRequest{
		Metadata: fabrica.Metadata{
			Name: "test-snapshot",
		},
		Spec: v1.DiscoverySnapshotSpec{
			RawData: rawData,
		},
	}

	body, err := json.Marshal(createReq)
	require.NoError(t, err)

	// 5. Simulate POST request
	req := httptest.NewRequest(http.MethodPost, "/discoverysnapshots", bytes.NewBuffer(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	r.ServeHTTP(w, req)

	// 6. Verify response
	assert.Equal(t, http.StatusCreated, w.Code)

	var response v1.DiscoverySnapshot
	err = json.NewDecoder(w.Body).Decode(&response)
	require.NoError(t, err)
	assert.Equal(t, "test-snapshot", response.Metadata.Name)
	assert.NotEmpty(t, response.Metadata.UID)

	// 7. Verify data is correctly persisted in storage layer
	persisted, err := storage.LoadDiscoverySnapshot(context.Background(), response.Metadata.UID)
	require.NoError(t, err)
	assert.Equal(t, response.Metadata.UID, persisted.Metadata.UID)

	// Compare unmarshaled versions to avoid issues with JSON formatting/ordering
	var expectedSpecs, actualSpecs []v1.DeviceSpec
	err = json.Unmarshal(rawData, &expectedSpecs)
	require.NoError(t, err)
	err = json.Unmarshal(persisted.Spec.RawData, &actualSpecs)
	require.NoError(t, err)
	assert.Equal(t, expectedSpecs, actualSpecs)
}

func TestGeneratedClientAndBackupIntegration(t *testing.T) {
	ctx := context.Background()
	client := enttest.Open(t, "sqlite3", "file:client-backup?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() {
		require.NoError(t, client.Close())
	})
	storage.SetEntClient(client)
	require.NoError(t, registerTestResourcePrefixes())

	router := chi.NewRouter()
	RegisterGeneratedRoutes(router)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	sdk, err := fabricaclient.NewClient(server.URL, server.Client(), zerolog.Nop())
	require.NoError(t, err)

	device, err := sdk.CreateDevice(ctx, fabricaclient.CreateDeviceRequest{
		Metadata: fabrica.Metadata{
			Name:   "backup-node",
			Labels: map[string]string{"site": "test"},
		},
		Spec: v1.DeviceSpec{DeviceType: "Node", SerialNumber: "backup-node-001"},
	})
	require.NoError(t, err)
	require.NotEmpty(t, device.Metadata.UID)

	device.Spec.Manufacturer = "Updated manufacturer"
	updated, err := sdk.UpdateDeviceSimple(ctx, device.Metadata.UID, device.Spec)
	require.NoError(t, err)
	assert.Equal(t, device.Spec, updated.Spec)
	assert.Equal(t, device.Metadata.Labels, updated.Metadata.Labels)

	rawData, err := json.Marshal([]v1.DeviceSpec{updated.Spec})
	require.NoError(t, err)
	snapshot, err := sdk.CreateDiscoverySnapshotSimple(ctx, "backup-snapshot", v1.DiscoverySnapshotSpec{RawData: rawData})
	require.NoError(t, err)
	require.NotEmpty(t, snapshot.Metadata.UID)

	backupDir := t.TempDir()
	require.NoError(t, runExport(ctx, "json", backupDir, nil, true))
	require.FileExists(t, filepath.Join(backupDir, "devices", "device-0.json"))
	require.FileExists(t, filepath.Join(backupDir, "discoverysnapshots", "discoverysnapshot-0.json"))
	importDir := t.TempDir()
	for name, resource := range map[string]interface{}{"device.json": updated, "snapshot.json": snapshot} {
		data, err := json.Marshal(resource)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(importDir, name), data, 0600))
	}
	_, err = client.Label.Delete().Exec(ctx)
	require.NoError(t, err)
	require.NoError(t, sdk.DeleteDevice(ctx, device.Metadata.UID))
	require.NoError(t, sdk.DeleteDiscoverySnapshot(ctx, snapshot.Metadata.UID))
	devices, err := sdk.GetDevices(ctx)
	require.NoError(t, err)
	require.Empty(t, devices)

	require.NoError(t, runImport(ctx, importDir, "upsert", false, false))
	restored, err := sdk.GetDevice(ctx, device.Metadata.UID)
	require.NoError(t, err)
	assert.Equal(t, updated.Spec, restored.Spec)
	assert.Equal(t, updated.Metadata.Labels, restored.Metadata.Labels)
	restoredSnapshot, err := sdk.GetDiscoverySnapshot(ctx, snapshot.Metadata.UID)
	require.NoError(t, err)
	assert.JSONEq(t, string(rawData), string(restoredSnapshot.Spec.RawData))
}
