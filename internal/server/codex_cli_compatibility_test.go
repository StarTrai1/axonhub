package server

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/llm"
)

func TestCodexCLICompatibility(t *testing.T) {
	binary := os.Getenv("PROBE_TEST_CODEX")
	if binary == "" {
		t.Skip("packaged CLI supplied by the hosted compatibility job")
	}
	model := os.Getenv("PROBE_TEST_MODEL")
	require.NotEmpty(t, model)
	h := newCodexRouteHarness(t)
	var turns, searches, whoami, catalogs, legacyRequests, resumedRequests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer upstream", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/models"):
			catalogs.Add(1)
			_, _ = fmt.Fprintf(w, `{"models":[{"slug":%q,"display_name":%q,"default_reasoning_level":"low","supported_reasoning_levels":[{"effort":"low","description":"Low"},{"effort":"ultra","description":"Ultra"},{"effort":"persistent","description":"Persistent"}],"shell_type":"disabled","visibility":"list","supported_in_api":true,"priority":0,"base_instructions":"Use the provided tools.","support_verbosity":true,"supports_reasoning_summaries":true,"truncation_policy":{"mode":"tokens","limit":12000},"experimental_supported_tools":["clock"],"additional_speed_tiers":["fast"],"input_modalities":["text","image","audio"],"service_tiers":[{"id":"priority","name":"Fast","description":"Fast mode"}],"tool_mode":"direct","defer_skill_tools":true,"short_skill_tool_descriptions":false,"defer_environment_context":false,"model_messages":{"persistent_turn_budget":{"instructions":"Gateway turn budget fixture.","deadline_template":"Finish by {{ deadline }}.","budget_seconds":1800,"refresh_interval_seconds":900}}}]}`, model, "AxonHub catalog "+model)
		case strings.HasSuffix(r.URL.Path, "/alpha/search"):
			searches.Add(1)
			body, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			assert.Equal(t, "gateway-fixture", gjson.GetBytes(body, "commands.search_query.0.q").String())
			_, _ = io.WriteString(w, `{"output":"gateway-search-receipt","results":[]}`)
		case strings.HasSuffix(r.URL.Path, "/responses"):
			body, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			assert.Equal(t, model, gjson.GetBytes(body, "model").String())
			assert.NotEmpty(t, gjson.GetBytes(body, "client_metadata.originator").String())
			assert.NotEqual(t, "ultrafast", gjson.GetBytes(body, "service_tier").String())
			assert.NotEqual(t, "pro", gjson.GetBytes(body, "reasoning.mode").String())
			n := turns.Add(1)
			var item map[string]any
			switch n {
			case 1:
				assert.Equal(t, "low", gjson.GetBytes(body, "reasoning.effort").String())
				assert.Equal(t, "detailed", gjson.GetBytes(body, "reasoning.summary").String())
				assert.Equal(t, "high", gjson.GetBytes(body, "text.verbosity").String())
				assert.Equal(t, "priority", gjson.GetBytes(body, "service_tier").String())
				item = map[string]any{"id": "fc_gateway", "type": "function_call", "status": "completed", "call_id": "call_gateway", "namespace": "web", "name": "run", "arguments": `{"search_query":[{"q":"gateway-fixture"}]}`}
			case 2, 3, 4, 5:
				if n == 2 {
					assert.Contains(t, string(body), "gateway-search-receipt")
				} else if n == 3 {
					assert.Contains(t, string(body), "continue-gateway-fixture")
					assert.Contains(t, string(body), "piped-gateway-context")
					assert.Contains(t, string(body), "gateway-answer-2")
				} else if n == 5 {
					assert.Contains(t, string(body), "legacy-seed")
					assert.Contains(t, string(body), "gateway-answer-4")
					assert.Contains(t, string(body), "resume-after-migration")
				}
				item = map[string]any{"id": fmt.Sprintf("msg_gateway_%d", n), "type": "message", "role": "assistant", "status": "completed", "phase": "final_answer", "content": []any{map[string]any{"type": "output_text", "text": fmt.Sprintf("gateway-answer-%d", n), "annotations": []any{}}}}
			default:
				http.Error(w, "unexpected inference", http.StatusBadRequest)
				return
			}
			id := fmt.Sprintf("resp_gateway_%d", n)
			w.Header().Set("Content-Type", "text/event-stream")
			events := []map[string]any{
				{"type": "response.created", "response": map[string]any{"id": id, "object": "response", "model": model, "status": "in_progress", "output": []any{}}},
				{"type": "response.output_item.done", "output_index": 0, "item": item},
				{"type": "response.completed", "response": map[string]any{"id": id, "object": "response", "model": model, "status": "completed", "output": []any{item}, "usage": map[string]int{"input_tokens": 10, "output_tokens": 3, "total_tokens": 13}}},
			}
			for i, e := range events {
				e["sequence_number"] = i
				data, err := json.Marshal(e)
				assert.NoError(t, err)
				_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e["type"], data)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(upstream.Close)
	h.source.Update().SetBaseURL(upstream.URL).SetSupportedModels([]string{model}).SetDefaultTestModel(model).
		SetEndpoints([]objects.ChannelEndpoint{{APIFormat: llm.APIFormatOpenAIResponse.String(), Transport: objects.ChannelEndpointTransportHTTP}, {APIFormat: llm.APIFormatOpenAISearch.String()}}).SaveX(h.ctx)
	ch, err := h.channels.GetChannel(h.ctx, h.source.ID)
	require.NoError(t, err)
	h.channels.SetEnabledChannelsForTest([]*biz.Channel{ch})
	require.NoError(t, h.system.SetCodexCompatibilitySettings(h.ctx, biz.CodexCompatibilitySettings{Enabled: true, ChannelID: &h.source.ID}))
	home, cwd := t.TempDir(), t.TempDir()
	cert, rootPEM := codexLoopbackCertificate(t)
	der, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	require.NoError(t, err)
	serverPEM, keyPEM := filepath.Join(home, "leaf.pem"), filepath.Join(home, "key.pem")
	require.NoError(t, os.WriteFile(serverPEM, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}), 0o600))
	require.NoError(t, os.WriteFile(keyPEM, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600))
	var lc net.ListenConfig
	slot, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	secureAddr := slot.Addr().(*net.TCPAddr)
	require.NoError(t, slot.Close())
	gateway := New(Config{Host: "127.0.0.1", HTTPS: HTTPSConfig{Enabled: true, Port: secureAddr.Port, CertFile: serverPEM, KeyFile: keyPEM}})
	gateway.Any("/*path", gin.WrapH(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/codex/v1/user-auth-credential/whoami":
			whoami.Add(1)
		case "/v1/responses":
			legacyRequests.Add(1)
		case "/codex/responses":
			if legacyRequests.Load() > 0 {
				resumedRequests.Add(1)
			}
		}
		h.router.ServeHTTP(w, r)
	})))
	require.NoError(t, gateway.Start(t.Context(), func(err error) { t.Errorf("gateway listener: %v", err) }))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		assert.NoError(t, gateway.Shutdown(ctx))
	})
	gatewayURL := "https://" + secureAddr.String()
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(rootPEM))
	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig:   &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2: true,
	}, Timeout: 5 * time.Second}
	t.Cleanup(client.CloseIdleConnections)
	for origin, protocol := range map[string]int{"http://" + gateway.server.Addr: 1, gatewayURL: 2} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, origin+"/codex/api/codex/accounts/check", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+h.key.Key)
		resp, err := client.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, protocol, resp.ProtoMajor)
	}
	base := gatewayURL + "/codex"
	certFile := filepath.Join(home, "gateway.pem")
	require.NoError(t, os.WriteFile(certFile, rootPEM, 0o600))
	auth, err := json.Marshal(map[string]string{"personal_access_token": h.key.Key})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(home, "auth.json"), auth, 0o600))
	config := fmt.Sprintf("model_provider=\"openai\"\nmodel=%q\nopenai_base_url=%q\nchatgpt_base_url=%q\nweb_search=\"live\"\ncli_auth_credentials_store=\"file\"\n[analytics]\nenabled=false\n[features]\nstandalone_web_search=true\nplugins=false\napps=false\n", model, base, base)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o600))
	runWithInput := func(input string, args ...string) string {
		ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, args...)
		if input != "" {
			cmd.Stdin = strings.NewReader(input)
		}
		cmd.Dir = cwd
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "CODEX_HOME=" + home, "CODEX_AUTHAPI_BASE_URL=" + base, "NO_PROXY=127.0.0.1,localhost", "HTTPS_PROXY=http://127.0.0.1:1", "HTTP_PROXY=http://127.0.0.1:1"}
		cmd.Env = append(cmd.Env, "CODEX_CA_CERTIFICATE="+certFile, "AXONHUB_FIXTURE_KEY="+h.key.Key)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return string(out)
	}
	run := func(args ...string) string { return runWithInput("", args...) }
	gatewayConfig := strings.Replace(config, `model_provider="openai"`, `model_provider="gateway"`, 1) +
		fmt.Sprintf("\n[model_providers.gateway]\nname=\"AxonHub\"\nbase_url=%q\nenv_key=\"AXONHUB_FIXTURE_KEY\"\n", base)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(gatewayConfig), 0o600))
	catalog := run("debug", "models")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o600))
	require.Contains(t, catalog, "AxonHub catalog "+model)
	require.Contains(t, catalog, "Gateway turn budget fixture.")
	require.Positive(t, catalogs.Load())
	first := run("exec", "--effort", "low", "--verbosity", "high", "--reasoning-summary", "detailed", "--service-tier", "fast", "--skip-git-repo-check", "--json", "search-gateway-fixture")
	var answer gjson.Result
	for line := range strings.SplitSeq(first, "\n") {
		event := gjson.Parse(line)
		if event.Get("type").String() == "item.completed" && event.Get("item.type").String() == "agent_message" && event.Get("item.text").String() == "gateway-answer-2" {
			answer = event.Get("item")
			break
		}
	}
	require.Equal(t, "final_answer", answer.Get("phase").String(), first)
	threadID := func(output string) string {
		for line := range strings.SplitSeq(output, "\n") {
			if gjson.Get(line, "type").String() == "thread.started" {
				return gjson.Get(line, "thread_id").String()
			}
		}
		t.Fatal("Codex did not report a thread ID")
		return ""
	}
	require.Contains(t, runWithInput("piped-gateway-context", "exec", "resume", "--skip-git-repo-check", "--json", threadID(first), "continue-gateway-fixture"), "gateway-answer-3")
	require.Positive(t, whoami.Load())
	require.Positive(t, catalogs.Load())
	require.EqualValues(t, 1, searches.Load())
	require.EqualValues(t, 3, turns.Load())

	legacyConfig := fmt.Sprintf("model=%q\nmodel_provider=\"OpenAI\"\n[model_providers.OpenAI]\nname=\"OpenAI\"\nbase_url=%q\nwire_api=\"responses\"\nrequires_openai_auth=true\n", model, gatewayURL+"/v1")
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(legacyConfig), 0o600))
	legacyAuth, err := json.Marshal(map[string]string{"auth_mode": "apikey", "OPENAI_API_KEY": h.key.Key})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(home, "auth.json"), legacyAuth, 0o600))
	seed := run("exec", "--skip-git-repo-check", "--json", "legacy-seed")
	require.Contains(t, seed, "gateway-answer-4")
	require.Positive(t, legacyRequests.Load())
	// Resume resolves the provider ID stored in the thread before it contacts the gateway.
	migrated := config + fmt.Sprintf("[model_providers.OpenAI]\nname=\"OpenAI\"\nbase_url=%q\nwire_api=\"responses\"\nrequires_openai_auth=true\nsupports_websockets=true\nsupports_standalone_web_search=true\n", base)
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(migrated), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(home, "auth.json"), auth, 0o600))
	require.Contains(t, run("exec", "resume", "-c", `model_provider="OpenAI"`, "--skip-git-repo-check", "--json", threadID(seed), "resume-after-migration"), "gateway-answer-5")
	require.Positive(t, resumedRequests.Load())
	require.EqualValues(t, 5, turns.Load())
}

// The CLI verifies server and CA roles separately. httptest's bundled certificate has CA:TRUE.
func codexLoopbackCertificate(t *testing.T) (tls.Certificate, []byte) {
	t.Helper()
	now := time.Now()
	root := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test root"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	rootPub, rootKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	rootDER, err := x509.CreateCertificate(rand.Reader, root, root, rootPub, rootKey)
	require.NoError(t, err)
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "localhost"},
		NotBefore: root.NotBefore, NotAfter: root.NotAfter, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}, DNSNames: []string{"localhost"},
	}
	leafPub, leafKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, root, leafPub, rootKey)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDER})
}
