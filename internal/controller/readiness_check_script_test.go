/*
Copyright 2026 Valkey Contributors.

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

package controller

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	firstRunID     = "4a1f0c9d8e7b6a5f4e3d2c1b0a9f8e7d6c5b4a39"
	restartedRunID = "b3e2d1c0f9a8b7c6d5e4f3a2b1c0d9e8f7a6b5c4"
)

// readinessReplies are the stub valkey-cli's answers to the readiness check:
// PONG to PING, info to INFO and clusterNodes to CLUSTER NODES. infoFails and
// clusterNodesFails make that call exit 1 after its answer.
type readinessReplies struct {
	info, clusterNodes           string
	infoFails, clusterNodesFails bool
}

// readinessRun is one run of scripts/readiness-check.sh.
type readinessRun struct {
	err   error
	out   string
	calls []string // the command of each valkey-cli call, in order
	auth  []string // "<VALKEYCLI_AUTH>|<arguments>" of each call
}

// runReadinessCheck runs the readiness check with a stub valkey-cli on PATH,
// stateFile as its record of the server's run_id and the operator password
// read from passwordFile.
func runReadinessCheck(t *testing.T, stateFile, passwordFile string, replies readinessReplies) readinessRun {
	t.Helper()
	dir := t.TempDir()
	quote := func(s string) string {
		return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
	}
	reply := func(name, content string, fails bool) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
		exit := "0"
		if fails {
			exit = "1"
		}
		return "cat " + quote(path) + "; exit " + exit
	}
	calls := filepath.Join(dir, "calls")
	stub := "#!/bin/sh\n" +
		"echo \"${VALKEYCLI_AUTH:-}|$*\" >> " + quote(calls+".auth") + "\n" +
		"case \" $* \" in\n" +
		"*\" PING \"*) echo PING >> " + quote(calls) + "; echo PONG ;;\n" +
		"*\" INFO \"*) echo INFO >> " + quote(calls) + "; " + reply("info", replies.info, replies.infoFails) + " ;;\n" +
		"*\" CLUSTER NODES \"*) echo CLUSTER NODES >> " + quote(calls) + "; " + reply("nodes", replies.clusterNodes, replies.clusterNodesFails) + " ;;\n" +
		"*) exit 97 ;;\n" +
		"esac\n"
	binDir := filepath.Join(dir, "bin")
	require.NoError(t, os.MkdirAll(binDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "valkey-cli"), []byte(stub), 0o755))

	cmd := exec.Command(shellPath, filepath.Join("scripts", "readiness-check.sh"))
	cmd.Env = append(os.Environ(),
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"VALKEY_READINESS_STATE_FILE="+stateFile,
		"VALKEY_OPERATOR_PASSWORD_FILE="+passwordFile,
	)
	out, err := cmd.CombinedOutput()
	run := readinessRun{err: err, out: string(out)}
	if b, err := os.ReadFile(calls); err == nil {
		run.calls = strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	}
	if b, err := os.ReadFile(calls + ".auth"); err == nil {
		run.auth = strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	}
	return run
}

// infoReply is a reply to INFO server persistence replication cluster, with
// the CRLF line endings Valkey sends.
func infoReply(runID string, replication ...string) string {
	lines := []string{"# Server", "redis_version:7.2.4", "run_id:" + runID, "tcp_port:6379", "",
		"# Persistence", "loading:0", ""}
	lines = append(lines, "# Replication")
	lines = append(lines, replication...)
	lines = append(lines, "", "# Cluster", "cluster_enabled:1")
	return strings.Join(lines, "\r\n") + "\r\n"
}

// replicaInfo is the INFO reply of a replica with the given link status,
// master_sync_in_progress and loading.
func replicaInfo(runID, link, syncing, loading string) string {
	info := infoReply(runID, "role:slave", "master_host:10.0.0.1", "master_link_status:"+link, "master_sync_in_progress:"+syncing)
	return strings.Replace(info, "loading:0", "loading:"+loading, 1)
}

// stateFileIn returns the path of the readiness state file in a new init
// volume, holding recorded unless it is empty.
func stateFileIn(t *testing.T, recorded string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "readiness-run-id")
	if recorded != "" {
		require.NoError(t, os.WriteFile(path, []byte(recorded+"\n"), 0o644))
	}
	return path
}

// recordedRunID returns the run_id the state file holds, or "" without one.
func recordedRunID(t *testing.T, stateFile string) string {
	t.Helper()
	b, err := os.ReadFile(stateFile)
	if os.IsNotExist(err) {
		return ""
	}
	require.NoError(t, err)
	return strings.TrimSpace(string(b))
}

func TestReadinessCheckScriptAfterAServerRestart(t *testing.T) {
	noPassword := filepath.Join(t.TempDir(), "missing")
	primaryLine := func(flags string) string {
		return primaryID + " 10.0.0.1:6379@16379 " + flags + " - 0 1760000000000 1 connected 0-16383\n"
	}
	replicaSelf := replicaID + " 10.0.0.2:6379@16379 myself,slave " + primaryID + " 0 1760000000000 1 connected\n"
	replicaNodes := primaryLine("master") + replicaSelf
	primaryInfo := infoReply(restartedRunID, "role:master", "connected_slaves:0")

	t.Run("the pod's first server passes on PING and is recorded", func(t *testing.T) {
		stateFile := stateFileIn(t, "")
		r := runReadinessCheck(t, stateFile, noPassword, readinessReplies{info: replicaInfo(firstRunID, "down", "1", "0")})
		require.NoError(t, r.err, r.out)
		assert.Equal(t, firstRunID, recordedRunID(t, stateFile))
		assert.Equal(t, []string{"PING", "INFO"}, r.calls)
		assert.NoFileExists(t, stateFile+".tmp")
	})

	t.Run("the recorded server passes on PING whatever its link", func(t *testing.T) {
		stateFile := stateFileIn(t, firstRunID)
		r := runReadinessCheck(t, stateFile, noPassword, readinessReplies{info: replicaInfo(firstRunID, "down", "1", "0")})
		require.NoError(t, r.err, r.out)
		assert.Equal(t, firstRunID, recordedRunID(t, stateFile))
		assert.Equal(t, []string{"PING", "INFO"}, r.calls)
	})

	t.Run("a restarted replica fails until it has synced, then is recorded", func(t *testing.T) {
		stateFile := stateFileIn(t, firstRunID)
		for _, step := range []struct {
			name, link, syncing, loading string
		}{
			{"mid-sync", "down", "1", "0"},
			{"loading", "up", "0", "1"},
			{"link down", "down", "0", "0"},
		} {
			r := runReadinessCheck(t, stateFile, noPassword, readinessReplies{
				info:         replicaInfo(restartedRunID, step.link, step.syncing, step.loading),
				clusterNodes: replicaNodes,
			})
			require.Error(t, r.err, step.name)
			assert.Contains(t, r.out, "has not synced from its primary yet: master_link_status:"+step.link+
				" master_sync_in_progress:"+step.syncing+" loading:"+step.loading, step.name)
			assert.Equal(t, []string{"PING", "INFO", "CLUSTER NODES"}, r.calls, step.name)
			assert.Equal(t, firstRunID, recordedRunID(t, stateFile), step.name)
		}

		r := runReadinessCheck(t, stateFile, noPassword, readinessReplies{info: replicaInfo(restartedRunID, "up", "0", "0")})
		require.NoError(t, r.err, r.out)
		assert.Equal(t, restartedRunID, recordedRunID(t, stateFile))
		assert.Equal(t, []string{"PING", "INFO"}, r.calls)

		// Recorded, it keeps passing when its link drops, as the gate does.
		r = runReadinessCheck(t, stateFile, noPassword, readinessReplies{info: replicaInfo(restartedRunID, "down", "0", "0")})
		require.NoError(t, r.err, r.out)
		assert.Equal(t, []string{"PING", "INFO"}, r.calls)
	})

	t.Run("a restarted primary passes unrecorded", func(t *testing.T) {
		self := replicaID + " 10.0.0.2:6379@16379 myself,master - 0 1760000000000 2 connected"
		for _, tt := range []struct{ name, nodes string }{
			{"with slots", self + " 0-16383\n"},
			{"without slots", self + "\n"},
			{"flags in another order", strings.Replace(self, "myself,master", "master,myself", 1) + "\n"},
			{"CRLF line endings", self + " 0-16383\r\n"},
		} {
			stateFile := stateFileIn(t, firstRunID)
			r := runReadinessCheck(t, stateFile, noPassword, readinessReplies{info: primaryInfo, clusterNodes: tt.nodes})
			require.NoError(t, r.err, tt.name+": "+r.out)
			assert.Equal(t, firstRunID, recordedRunID(t, stateFile), tt.name)
		}
	})

	t.Run("a restarted primary told to replicate fails until it has synced", func(t *testing.T) {
		// After the replica hand-off the server starts as a new, slotless
		// primary, and the operator attaches it with CLUSTER REPLICATE.
		stateFile := stateFileIn(t, firstRunID)
		r := runReadinessCheck(t, stateFile, noPassword, readinessReplies{
			info:         primaryInfo,
			clusterNodes: replicaID + " 10.0.0.2:6379@16379 myself,master - 0 1760000000000 0 connected\n",
		})
		require.NoError(t, r.err, r.out)

		r = runReadinessCheck(t, stateFile, noPassword, readinessReplies{
			info:         replicaInfo(restartedRunID, "down", "1", "0"),
			clusterNodes: replicaNodes,
		})
		require.Error(t, r.err)
		assert.Equal(t, firstRunID, recordedRunID(t, stateFile))

		r = runReadinessCheck(t, stateFile, noPassword, readinessReplies{info: replicaInfo(restartedRunID, "up", "0", "0")})
		require.NoError(t, r.err, r.out)
		assert.Equal(t, restartedRunID, recordedRunID(t, stateFile))
	})

	t.Run("a restarted replica whose primary is marked failed passes unrecorded", func(t *testing.T) {
		for _, tt := range []struct {
			name, nodes string
			passes      bool
		}{
			{"fail", primaryLine("master,fail") + replicaSelf, true},
			{"fail?", primaryLine("master,fail?") + replicaSelf, true},
			{"listed after the replica", replicaSelf + primaryLine("master,fail"), true},
			{"a healthy primary", replicaNodes, false},
			{"a flag substring is not fail", primaryLine("master,nofailover") + replicaSelf, false},
			{"another failed node is not the primary", replicaNodes + otherID + " 10.0.0.3:6379@16379 master,fail - 0 0 2 connected\n", false},
			{"the primary missing", replicaSelf, false},
		} {
			stateFile := stateFileIn(t, firstRunID)
			r := runReadinessCheck(t, stateFile, noPassword, readinessReplies{
				info:         replicaInfo(restartedRunID, "down", "0", "0"),
				clusterNodes: tt.nodes,
			})
			assert.Equal(t, tt.passes, r.err == nil, tt.name+": "+r.out)
			assert.Equal(t, firstRunID, recordedRunID(t, stateFile), tt.name)
		}
	})

	t.Run("a myself line that is not a primary or a replica fails", func(t *testing.T) {
		for _, tt := range []struct{ name, nodes string }{
			{"no myself line", primaryLine("master")},
			{"conflicting role flags", primaryLine("master") + strings.Replace(replicaSelf, "myself,slave", "myself,master,slave", 1)},
			{"a flag substring is not myself", primaryLine("master") + strings.Replace(replicaSelf, "myself,slave", "notmyself,master", 1)},
			{"an empty reply", ""},
		} {
			r := runReadinessCheck(t, stateFileIn(t, firstRunID), noPassword, readinessReplies{
				info:         replicaInfo(restartedRunID, "down", "0", "0"),
				clusterNodes: tt.nodes,
			})
			require.Error(t, r.err, tt.name)
		}
	})

	t.Run("a missing or unreadable state file counts as the pod's first server", func(t *testing.T) {
		for _, tt := range []struct {
			name    string
			prepare func(t *testing.T, stateFile string)
		}{
			{"missing", func(*testing.T, string) {}},
			{"empty", func(t *testing.T, stateFile string) {
				require.NoError(t, os.WriteFile(stateFile, nil, 0o644))
			}},
			{"unreadable", func(t *testing.T, stateFile string) {
				if os.Geteuid() == 0 {
					t.Skip("root reads a file of mode 0")
				}
				require.NoError(t, os.WriteFile(stateFile, []byte(firstRunID+"\n"), 0o000))
			}},
		} {
			t.Run(tt.name, func(t *testing.T) {
				stateFile := stateFileIn(t, "")
				tt.prepare(t, stateFile)
				r := runReadinessCheck(t, stateFile, noPassword, readinessReplies{info: replicaInfo(restartedRunID, "down", "1", "0")})
				require.NoError(t, r.err, r.out)
				assert.Equal(t, restartedRunID, recordedRunID(t, stateFile))
				assert.Equal(t, []string{"PING", "INFO"}, r.calls)
			})
		}
	})

	t.Run("a pod without the init volume keeps the PING check", func(t *testing.T) {
		stateFile := filepath.Join(t.TempDir(), "init", "readiness-run-id")
		r := runReadinessCheck(t, stateFile, noPassword, readinessReplies{info: replicaInfo(restartedRunID, "down", "1", "0")})
		require.NoError(t, r.err, r.out)
		assert.Equal(t, []string{"PING"}, r.calls)
		assert.NoFileExists(t, stateFile)
	})

	t.Run("a server without cluster mode keeps the PING check", func(t *testing.T) {
		stateFile := stateFileIn(t, firstRunID)
		info := strings.Replace(replicaInfo(restartedRunID, "down", "1", "0"), "cluster_enabled:1", "cluster_enabled:0", 1)
		r := runReadinessCheck(t, stateFile, noPassword, readinessReplies{info: info})
		require.NoError(t, r.err, r.out)
		assert.Equal(t, []string{"PING", "INFO"}, r.calls)
		assert.Equal(t, firstRunID, recordedRunID(t, stateFile))
	})

	t.Run("a failed INFO fails the check", func(t *testing.T) {
		for _, tt := range []struct {
			name    string
			replies readinessReplies
			want    string
		}{
			{"exit status", readinessReplies{info: "ERR unknown", infoFails: true}, "INFO failed: ERR unknown"},
			{"no run_id", readinessReplies{info: strings.Replace(infoReply(firstRunID), "run_id:", "id:", 1)}, "INFO returned no run_id"},
		} {
			stateFile := stateFileIn(t, "")
			r := runReadinessCheck(t, stateFile, noPassword, tt.replies)
			require.Error(t, r.err, tt.name)
			assert.Contains(t, r.out, tt.want, tt.name)
			assert.NoFileExists(t, stateFile, tt.name)
		}
	})

	t.Run("a failed CLUSTER NODES fails a restarted replica", func(t *testing.T) {
		r := runReadinessCheck(t, stateFileIn(t, firstRunID), noPassword, readinessReplies{
			info:              replicaInfo(restartedRunID, "down", "0", "0"),
			clusterNodes:      replicaID + " 10.0.0.2:6379@16379 myself,master - 0 0 2 connected 0-16383\n",
			clusterNodesFails: true,
		})
		require.Error(t, r.err)
		assert.Contains(t, r.out, "CLUSTER NODES failed")
	})

	t.Run("every call authenticates as _operator with the mounted password", func(t *testing.T) {
		passwordFile := filepath.Join(t.TempDir(), operatorUser)
		require.NoError(t, os.WriteFile(passwordFile, []byte("s3cr3t\n"), 0o644))
		r := runReadinessCheck(t, stateFileIn(t, firstRunID), passwordFile, readinessReplies{
			info:         replicaInfo(restartedRunID, "down", "1", "0"),
			clusterNodes: replicaNodes,
		})
		require.Error(t, r.err)
		require.Len(t, r.auth, 3)
		for _, line := range r.auth {
			assert.True(t, strings.HasPrefix(line, "s3cr3t|"), line)
			assert.Contains(t, line, "--user "+operatorUser)
			assert.NotContains(t, strings.TrimPrefix(line, "s3cr3t|"), "s3cr3t", "the password stays off the command line")
		}
	})
}
