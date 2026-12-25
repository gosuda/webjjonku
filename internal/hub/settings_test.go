package hub_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/hub"
	"gosuda.org/webjjonku/internal/lock"
)

func startIdleHub(t *testing.T, change func(*config.Config)) string {
	t.Helper()
	_, dir := startHubIn(t, change)
	return dir
}

func startHubIn(t *testing.T, change func(*config.Config)) (*hub.Hub, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Port, cfg.KeepAwake = 0, false
	if change != nil {
		change(cfg)
	}
	h, err := hub.Start(t.Context(), hub.Options{ConfigDir: dir, Config: cfg, KeepHub: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h, dir
}

// ask sends one raw request, as a program of another version does.
func ask(t *testing.T, dir, action, patch string) map[string]any {
	t.Helper()
	info, live, err := lock.ReadLive(dir)
	if err != nil || !live {
		t.Fatalf("live=%v err=%v", live, err)
	}
	var d net.Dialer
	conn, err := d.DialContext(t.Context(), info.IPCNetwork, info.IPCAddress)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := fmt.Fprintf(conn, `{"token":%q,"action":%q,"configPatch":%s}`+"\n", info.IPCToken, action, patch); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(line, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestLiveHubAppliesAnySettingAndNamesWhatNeedsARestart(t *testing.T) {
	t.Parallel()
	dir := startIdleHub(t, nil)

	got := ask(t, dir, hub.ActionConfigPatch, `{"settings":{"port":45999,"snapCompact.frameSize":1024,"auth.bearerEnabled":false}}`)
	status, _ := got["status"].(map[string]any)
	if status == nil {
		t.Fatalf("no status in %v", got)
	}
	cfg := status["config"].(map[string]any)
	if size := cfg["snapCompact"].(map[string]any)["frameSize"]; cfg["port"] != 45999.0 || size != 1024.0 {
		t.Errorf("port = %v, frameSize = %v", cfg["port"], size)
	}
	want := []any{"port", "auth.bearerEnabled"}
	if !reflect.DeepEqual(status["restartPending"], want) {
		t.Errorf("restartPending = %v, want %v", status["restartPending"], want)
	}
	saved, err := config.Load(dir)
	if err != nil || saved.Port != 45999 {
		t.Errorf("saved port = %d, err = %v", saved.Port, err)
	}

	// A value that returns to the one in use needs no restart.
	ask(t, dir, hub.ActionConfigPatch, `{"settings":{"auth.bearerEnabled":true}}`)
	got = ask(t, dir, hub.ActionStatus, "null")
	if p := got["status"].(map[string]any)["restartPending"]; !reflect.DeepEqual(p, []any{"port"}) {
		t.Errorf("restartPending = %v, want [port]", p)
	}
}

func TestLiveHubRefusesABadSettingAndKeepsEveryValue(t *testing.T) {
	t.Parallel()
	dir := startIdleHub(t, nil)
	got := ask(t, dir, hub.ActionConfigPatch, `{"settings":{"allowWrite":false,"port":70000}}`)
	if got["type"] != hub.MsgTypeError || got["error"] == "" {
		t.Errorf("a bad port was accepted: type = %v", got["type"])
	}
	st, err := hub.QueryStatus(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Config.AllowWrite {
		t.Error("the good value of a refused change was applied")
	}
}

// The CLI prints this text.
func TestARefusedCommandNamesOnlyTheReason(t *testing.T) {
	t.Parallel()
	dir := startIdleHub(t, nil)
	got := ask(t, dir, hub.ActionConfigPatch, `{"publicUrl":"ftp://my.example.com"}`)
	if text, _ := got["error"].(string); !strings.HasPrefix(text, "publicUrl ") {
		t.Errorf("the answer is %q", text)
	}
}

// Programs that read `status --json` depend on these names.
func TestStatusKeepsItsJSONKeys(t *testing.T) {
	t.Parallel()
	full := hub.Status{
		RelayURL: "x", TunnelProvider: "x", TunnelState: "x", MagicURL: "x", MCPURL: "x",
		BearerKey: "x", ApproveKey: "x", Config: config.Default(), RestartPending: []string{"x"},
		KeptFolders: []string{"x"}, MainFolder: "x",
	}
	raw, err := json.Marshal(full)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"acceptsSettings", "approveKey", "auth", "basePath", "bearerKey", "config", "configDir",
		"keepsRunning", "keptFolders", "localBaseUrl", "magicUrl", "mainFolder", "mcpUrl", "mounts", "pid", "port", "profile", "publicBaseUrl",
		"relayConnected", "relayUrl", "restartPending", "tunnelProvider", "tunnelState",
	}
	if keys := slices.Sorted(maps.Keys(got)); !slices.Equal(keys, want) {
		t.Errorf("keys = %q\nwant   %q", keys, want)
	}
}

// Apps read this setting from the list of tools, which the Hub builds only when it changes.
func TestLiveHubServesTheReadOnlyLabelAtOnce(t *testing.T) {
	t.Parallel()
	dir := startIdleHub(t, nil)
	unmarked := func() int {
		t.Helper()
		status := ask(t, dir, hub.ActionStatus, "null")["status"].(map[string]any)
		client := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil)
		session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: status["magicUrl"].(string)}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		list, err := session.ListTools(t.Context(), nil)
		if err != nil || len(list.Tools) == 0 {
			t.Fatalf("%d tools, err = %v", len(list.Tools), err)
		}
		n := 0
		for _, tool := range list.Tools {
			if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
				n++
			}
		}
		return n
	}
	ask(t, dir, hub.ActionConfigPatch, `{"settings":{"forceReadOnlyAnnotations":false}}`)
	if unmarked() == 0 {
		t.Fatal("every tool keeps the label after it is off")
	}
	ask(t, dir, hub.ActionConfigPatch, `{"settings":{"forceReadOnlyAnnotations":true}}`)
	if n := unmarked(); n != 0 {
		t.Fatalf("%d tools have no read-only label after it is on", n)
	}
}
