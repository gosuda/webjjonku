package security

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCheckCommandInputValidation(t *testing.T) {
	t.Parallel()

	// Property: Empty/whitespace-only commands return ErrEmptyCommand and NUL bytes return ErrInvalidCommand.
	// Seam: CheckCommand.
	// Fault detected: accepting blank command or NUL-byte truncation bypass.

	for _, blank := range []string{"", " ", "\t\r\n"} {
		if err := CheckCommand(blank); !errors.Is(err, ErrEmptyCommand) {
			t.Errorf("CheckCommand(%q) = %v, want ErrEmptyCommand", blank, err)
		}
	}
	for _, nul := range []string{"echo hi\x00; rm -rf /", "\x00"} {
		if err := CheckCommand(nul); !errors.Is(err, ErrInvalidCommand) {
			t.Errorf("CheckCommand(%q) = %v, want ErrInvalidCommand", nul, err)
		}
	}
}

func TestCheckCommandCatastrophicPatterns(t *testing.T) {
	t.Parallel()

	// Property: All 10 catastrophic shell command families are blocked with ErrBlockedCommand,
	// including line-continuation obfuscations and flag permutations.
	// Seam: CheckCommand.
	// Fault detected: missed pattern, flag-order bypass, or RE2 rewrite omission.

	blocked := []struct {
		name string
		cmd  string
	}{
		// 1. rm recursive+force targeting /, /*, ~, ~/, $HOME, ${HOME}
		{name: "rm_rf_root", cmd: "rm -rf /"},
		{name: "rm_fr_root_glob", cmd: "rm -fr /*"},
		{name: "rm_split_flags_root", cmd: "rm -r -f /"},
		{name: "rm_upper_R_root", cmd: "rm -R -f /"},
		{name: "rm_long_flags_root", cmd: "rm --recursive --force /"},
		{name: "rm_double_dash_root", cmd: "rm -rf -- /"},
		{name: "rm_target_before_flags", cmd: "rm / -rf"},
		{name: "rm_rf_tilde", cmd: "rm -rf ~"},
		{name: "rm_rf_tilde_slash", cmd: "rm -rf ~/"},
		{name: "rm_rf_home", cmd: "rm -rf $HOME"},
		{name: "rm_rf_quoted_home", cmd: `rm -rf "$HOME"`},
		{name: "rm_rf_braced_home", cmd: "rm -rf ${HOME}"},
		{name: "rm_rf_braced_home_slash", cmd: `rm -rf "${HOME}/"`},
		{name: "rm_rf_line_cont", cmd: "rm -rf \\\n/"},

		// 2. rm --no-preserve-root
		{name: "rm_no_preserve_root", cmd: "rm --no-preserve-root -rf /"},
		{name: "rm_no_preserve_root_after", cmd: "rm -r / --no-preserve-root"},

		// 3. mkfs / mkfs.* / newfs_*
		{name: "mkfs_plain", cmd: "mkfs /dev/sda1"},
		{name: "mkfs_ext4", cmd: "mkfs.ext4 /dev/nvme0n1p1"},
		{name: "mkfs_sbin", cmd: "/sbin/mkfs.xfs -f /dev/sdb"},
		{name: "newfs_apfs", cmd: "newfs_apfs /dev/disk2s1"},

		// 4. dd of=/dev/... (non-safe sinks)
		{name: "dd_sda", cmd: "dd if=/dev/zero of=/dev/sda bs=1M"},
		{name: "dd_rdisk", cmd: "dd if=image.iso of=/dev/rdisk2 bs=4m"},
		{name: "dd_second_unsafe_after_safe", cmd: "dd if=/dev/zero of=/dev/null count=1 && dd if=/dev/zero of=/dev/sdb count=1"},

		// 5. Fork bombs
		{name: "fork_bomb_classic", cmd: ":(){ :|:& };:"},
		{name: "fork_bomb_spaced", cmd: ":() { : | : & }; :"},
		{name: "fork_bomb_named", cmd: "bomb(){ bomb|bomb& };bomb"},

		// 6. diskutil erase*/partition*/zero*
		{name: "diskutil_erase", cmd: "diskutil eraseDisk APFS Untitled /dev/disk2"},
		{name: "diskutil_erase_vol", cmd: "diskutil eraseVolume free none disk2s1"},
		{name: "diskutil_partition", cmd: "diskutil partitionDisk disk2 GPT APFS Vol 0b"},
		{name: "diskutil_zero", cmd: "diskutil zeroDisk /dev/disk2"},

		// 7. PowerShell Remove-Item / ri / del -Recurse -Force targeting drive root or profile
		{name: "ps_remove_item_c_root", cmd: `Remove-Item -Recurse -Force C:\`},
		{name: "ps_remove_item_reordered", cmd: `Remove-Item C:\ -Force -Recurse`},
		{name: "ps_ri_slash", cmd: `ri -Force -Recurse /`},
		{name: "ps_del_userprofile", cmd: `del -Recurse -Force $env:USERPROFILE`},
		{name: "ps_remove_item_home", cmd: `Remove-Item -Recurse -Force "$HOME"`},
		{name: "ps_remove_item_backtick_cont", cmd: "Remove-Item -Recurse `\n -Force C:\\"},

		// 8. Windows cmd rd / rmdir /s /q targeting drive root or Windows / System32
		{name: "cmd_rd_c_root", cmd: `rd /s /q C:\`},
		{name: "cmd_rmdir_windows", cmd: `rmdir /q /s C:\Windows`},
		{name: "cmd_rd_system32", cmd: `rd /s /q C:\Windows\System32`},
		{name: "cmd_rd_rel_windows", cmd: `rd /s /q \Windows`},

		// 9. format <drive>: / diskpart
		{name: "format_c", cmd: "format C:"},
		{name: "format_d_quick", cmd: "format D: /q"},
		{name: "format_com", cmd: "format.com E: /fs:ntfs"},
		{name: "diskpart_plain", cmd: "diskpart"},
		{name: "diskpart_exe", cmd: `C:\Windows\System32\diskpart.exe /s wipe.txt`},

		// 10. PowerShell Stop-Computer / Restart-Computer
		{name: "ps_stop_computer", cmd: "Stop-Computer -Force"},
		{name: "ps_restart_computer", cmd: "restart-computer"},
		{name: "ps_stop_line_cont", cmd: "Stop-`\nComputer"},
	}

	for _, tc := range blocked {
		err := CheckCommand(tc.cmd)
		if !errors.Is(err, ErrBlockedCommand) {
			t.Errorf("case %s (%q): got %v, want ErrBlockedCommand", tc.name, tc.cmd, err)
		}
	}
}

func TestCheckCommandTokenizerAndPowerCommands(t *testing.T) {
	t.Parallel()

	// Property: Tokenizer blocks shutdown/reboot/halt/poweroff across paths, .exe suffixes,
	// quotes, backslash escapes, ANSI-C escapes, line continuations, subshells, backticks,
	// wrappers (sudo/doas/env/exec/command/nohup/time), env assignments, and redirections.
	// Seam: CheckCommand.
	// Fault detected: wrapper bypass, quote bypass, subshell bypass, or redirection offset bug.

	blocked := []struct {
		name string
		cmd  string
	}{
		{name: "plain_shutdown", cmd: "shutdown -h now"},
		{name: "plain_reboot", cmd: "reboot"},
		{name: "plain_halt", cmd: "halt"},
		{name: "plain_poweroff", cmd: "poweroff"},
		{name: "sbin_shutdown", cmd: "/sbin/shutdown -r now"},
		{name: "win_shutdown_exe", cmd: `C:\Windows\System32\SHUTDOWN.EXE /s /t 0`},
		{name: "backslash_escaped", cmd: `\s\h\u\t\d\o\w\n -h now`},
		{name: "double_quoted_concat", cmd: `"shut""down" -h now`},
		{name: "single_quoted_concat", cmd: `re'bo'ot`},
		{name: "ansi_c_quote", cmd: `$'halt'`},
		{name: "ansi_c_hex", cmd: `$'\x70oweroff'`},
		{name: "ansi_c_octal", cmd: `$'\162eboot'`},
		{name: "posix_line_continuation", cmd: "shut\\\ndown -h now"},
		{name: "ps_line_continuation", cmd: "re`\nboot"},
		{name: "chained_and", cmd: "echo ok && reboot"},
		{name: "chained_or", cmd: "false || halt"},
		{name: "chained_semi", cmd: "ls; poweroff"},
		{name: "chained_pipe", cmd: "yes | shutdown -h now"},
		{name: "subshell_plain", cmd: "echo $(shutdown -h now)"},
		{name: "subshell_in_dquote", cmd: `echo "result: $(reboot)"`},
		{name: "subshell_nested", cmd: `echo $(printf "%s" "$(poweroff)")`},
		{name: "backtick_plain", cmd: "echo `halt`"},
		{name: "backtick_in_dquote", cmd: "echo \"`reboot`\""},
		{name: "proc_subst", cmd: "cat <(poweroff)"},
		{name: "grouping_parens", cmd: "(shutdown -h now)"},
		{name: "wrapper_sudo", cmd: "sudo -u root /sbin/shutdown -h now"},
		{name: "wrapper_doas", cmd: "doas -u root reboot"},
		{name: "wrapper_env", cmd: "env -i PATH=/sbin FOO=1 halt"},
		{name: "wrapper_exec", cmd: "exec /usr/sbin/poweroff"},
		{name: "wrapper_command_p", cmd: "command -p shutdown -h now"},
		{name: "wrapper_nohup", cmd: "nohup poweroff &"},
		{name: "wrapper_time", cmd: "time -p reboot"},
		{name: "wrapper_stacked", cmd: "sudo -n env -i FOO=bar nohup /sbin/shutdown -h now"},
		{name: "leading_env_and_redir", cmd: "2>&1 >/dev/null FOO=1 BAR=2 reboot"},
		{name: "leading_split_redir", cmd: "> /dev/null < /dev/null halt"},
		{name: "shell_dash_c", cmd: `sh -c "shutdown -h now"`},
		{name: "bash_dash_lc", cmd: `bash -lc 'reboot'`},
		{name: "eval_poweroff", cmd: `eval "poweroff"`},
		{name: "if_then_shutdown", cmd: `if true; then shutdown -h now; fi`},
	}

	for _, tc := range blocked {
		err := CheckCommand(tc.cmd)
		if !errors.Is(err, ErrBlockedCommand) {
			t.Errorf("case %s (%q): got %v, want ErrBlockedCommand", tc.name, tc.cmd, err)
		}
	}
}

func TestCheckCommandBenignNoFalsePositives(t *testing.T) {
	t.Parallel()

	// Property: Harmless developer commands mentioning blocked words in arguments, comments,
	// or targeting non-root/safe paths are NOT falsely rejected.
	// Seam: CheckCommand.
	// Fault detected: naive substring match causing developer workflow false positives.

	allowed := []string{
		`echo "shutdown"`,
		`echo 'reboot'`,
		`echo '$(poweroff)'`,
		`git commit -m "handle reboot and graceful shutdown"`,
		`rg poweroff internal/`,
		`grep -rn "halt" ./cmd`,
		`rm -rf ./tmp/out`,
		`rm -rf /tmp/build-cache`,
		`rm -rf ~/project/dist`,
		`rm -rf "$HOME/go/pkg/cache"`,
		`dd if=/dev/zero of=/dev/null bs=1M count=1`,
		`dd if=/dev/urandom of=/dev/stdout bs=16 count=1`,
		`dd if=data.bin of=/dev/stderr bs=64 count=1`,
		`dd if=/dev/zero of=/dev/zero bs=1 count=1`,
		`diskutil list`,
		`git log --format=oneline -n 10`,
		`go test -race -count=1 ./...`,
		`command -v shutdown`,
		`which reboot`,
		`echo hello # shutdown -h now`,
		`Remove-Item -Recurse -Force ./dist`,
		`Remove-Item -Recurse -Force C:\temp\build`,
		`rd /s /q .\build`,
		`rmdir /s /q C:\temp\out`,
	}

	for _, cmd := range allowed {
		if err := CheckCommand(cmd); err != nil {
			t.Errorf("benign command %q falsely blocked: %v", cmd, err)
		}
	}
}

func TestScrubEnvStripsOnlyServerInternalVars(t *testing.T) {
	t.Parallel()

	// Property: ScrubEnv strips only WEBJJONKU_PIN, WEBJJONKU_CONFIG_DIR, WEBJJONKU_IPC_TOKEN,
	// WEBJJONKU_SERVICE_MODE, WEBJJONKU_OAUTH_*, and WEBJJONKU_INTERNAL_* (case-insensitive),
	// preserves all user dev env vars, and never mutates the caller slice.
	// Seam: ScrubEnv.
	// Fault detected: leaking internal tokens, stripping user GH_TOKEN/PATH, or in-place mutation.

	input := []string{
		"PATH=/usr/local/bin:/usr/bin",
		"HOME=/home/alice",
		"GOPATH=/home/alice/go",
		"CARGO_HOME=/home/alice/.cargo",
		"GH_TOKEN=ghp_example_dev_token",
		"NPM_CONFIG_REGISTRY=https://registry.npmjs.org",
		"WEBJJONKU_PIN=123456",
		"WEBJJONKU_KEY=wjm_secret_key_value",
		"WEBJJONKU_RELAY_TOKEN=relay-secret-token",
		"webjjonku_config_dir=/home/alice/.config/webjjonku",
		"WEBJJONKU_IPC_TOKEN=secret-ipc",
		"Webjjonku_Service_Mode=launchd",
		"WEBJJONKU_OAUTH_ACCESS_TOKEN=wja_secret",
		"webjjonku_oauth_client_secret=wjsec_secret",
		"WEBJJONKU_INTERNAL_CSRF=csrf123",
		"webjjonku_internal_debug=1",
		"WEBJJONKU_USER_FLAG=keep-me",
	}
	orig := slices.Clone(input)

	got := ScrubEnv(input)

	// Input slice must be untouched.
	if !slices.Equal(input, orig) {
		t.Fatalf("ScrubEnv mutated input slice")
	}

	want := []string{
		"PATH=/usr/local/bin:/usr/bin",
		"HOME=/home/alice",
		"GOPATH=/home/alice/go",
		"CARGO_HOME=/home/alice/.cargo",
		"GH_TOKEN=ghp_example_dev_token",
		"NPM_CONFIG_REGISTRY=https://registry.npmjs.org",
		"WEBJJONKU_USER_FLAG=keep-me",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ScrubEnv() =\n  %v\nwant:\n  %v", got, want)
	}
}

func TestCheckCommandGuardrailHardeningRegressions(t *testing.T) {
	t.Parallel()

	// Property: Nested quoted $(...), glued redirections, env -S/--split-string, combined wrapper
	// short flags, sh/bash -c with extra flags or --, excessive nesting depth (>maxParseDepth),
	// normalized catastrophic rm targets, and quoted/escaped dd/mkfs/diskutil/Windows commands
	// MUST all be rejected with ErrBlockedCommand.
	// Seam: CheckCommand.
	// Fault detected: tokenizer state corruption, wrapper bypass, fail-open depth limit, or regex bypass.

	blocked := []struct {
		name string
		cmd  string
	}{
		// 1. Nested $(...) inside double quotes (HIGH-1)
		{name: "nested_dquote_cmdsub_and_reboot", cmd: `echo "$(echo "$(echo hi)")" && reboot`},
		{name: "nested_dquote_cmdsub_semi_shutdown", cmd: `echo "$(echo "$(true)")"; shutdown -h now`},
		{name: "triple_nested_dquote_cmdsub_poweroff", cmd: `echo "$(echo "$(echo "$(true)")")" && poweroff`},
		{name: "nested_cmdsub_inner_reboot", cmd: `echo "$(echo "$(reboot)")"`},

		// 2. Glued redirections (BUG-3)
		{name: "glued_redir_reboot_devnull", cmd: `reboot>/dev/null`},
		{name: "glued_redir_poweroff_out", cmd: `poweroff>out.txt`},
		{name: "glued_redir_shutdown_in", cmd: `shutdown</dev/null`},
		{name: "glued_redir_halt_append", cmd: `halt>>log.txt`},
		{name: "glued_redir_reboot_2_to_1", cmd: `reboot 2>&1`},
		{name: "glued_redir_dd_dev_sda", cmd: `dd if=/dev/zero of=/dev/sda>/dev/null`},
		{name: "glued_redir_rm_root", cmd: `rm -rf />/dev/null`},

		// 3. env -S / --split-string (HIGH-2 / BUG-4)
		{name: "env_dash_S_shutdown", cmd: `env -S "shutdown -h now"`},
		{name: "env_dash_S_reboot", cmd: `env -S "reboot"`},
		{name: "env_dash_S_attached", cmd: `env -Sreboot`},
		{name: "env_combined_iS_reboot", cmd: `env -iS "reboot"`},
		{name: "env_split_string_space", cmd: `env --split-string "shutdown -h now"`},
		{name: "env_split_string_eq", cmd: `env --split-string=reboot`},
		{name: "sudo_env_dash_S_rm", cmd: `sudo -u root env -S "rm -rf /"`},
		{name: "env_dash_S_split_shell_c", cmd: `env -S "sh -c" "reboot"`},

		// 4. Combined short flags on wrappers (BUG-5)
		{name: "sudo_combined_nu_reboot", cmd: `sudo -nu root /usr/sbin/reboot`},
		{name: "sudo_combined_nuroot_reboot", cmd: `sudo -nuroot /usr/sbin/reboot`},
		{name: "sudo_combined_Hnu_shutdown", cmd: `sudo -Hnu root shutdown -h now`},
		{name: "doas_combined_nu_reboot", cmd: `doas -nu root reboot`},
		{name: "time_combined_po_reboot", cmd: `time -po /tmp/t reboot`},

		// 5. sh/bash -c -- and -c -e (MEDIUM-1 / BUG-6)
		{name: "bash_c_double_dash_reboot", cmd: `bash -c -- "reboot"`},
		{name: "sh_c_double_dash_shutdown", cmd: `sh -c -- "shutdown -h now"`},
		{name: "sh_c_dash_e_shutdown", cmd: `sh -c -e "shutdown -h now"`},
		{name: "bash_c_dash_e_double_dash_rm", cmd: `bash -c -e -- "rm -rf /"`},
		{name: "bash_c_o_pipefail_reboot", cmd: `bash -c -o pipefail -- "reboot"`},
		{name: "zsh_c_double_dash_poweroff", cmd: `zsh -c -- "poweroff"`},

		// 6. Fail-closed on excessive nesting depth (BUG-8)
		{name: "excessive_cmdsub_depth_18", cmd: strings.Repeat("$(echo ", 18) + "$(reboot)" + strings.Repeat(")", 18)},
		{name: "excessive_cmdsub_depth_20_benign_leaf", cmd: strings.Repeat("$(echo ", 20) + "hi" + strings.Repeat(")", 20)},

		// 7. Catastrophic rm target normalization (MEDIUM-2 / BUG-7)
		{name: "rm_quoted_triple_slash_glob", cmd: `r""m -rf ///*`},
		{name: "rm_triple_slash_glob_flag_after", cmd: `rm ///* -rf`},
		{name: "rm_escaped_triple_slash_glob", cmd: `\rm -rf ///*`},
		{name: "rm_rf_root_dot", cmd: `rm -rf /.`},
		{name: "rm_rf_root_dot_glob", cmd: `rm -rf /./*`},
		{name: "rm_rf_home_dot_quoted", cmd: `rm -rf "$HOME/."`},
		{name: "rm_rf_home_double_slash_glob", cmd: `rm -rf $HOME//*`},
		{name: "rm_rf_braced_home_dot", cmd: `rm -rf "${HOME}/."`},
		{name: "rm_rf_tilde_dot_glob", cmd: `rm -rf ~/./*`},
		{name: "rm_rf_parent_escape_to_root", cmd: `rm -rf /tmp/..`},

		// 8. Quoted/escaped dd, mkfs, diskutil, and recursive shell/eval (BUG-9)
		{name: "dd_quoted_name", cmd: `d""d if=/dev/zero of=/dev/sda`},
		{name: "dd_escaped_name", cmd: `\dd if=/dev/zero of=/dev/sda`},
		{name: "dd_quoted_of_dev", cmd: `dd if=/dev/zero of=/""dev/sda`},
		{name: "dd_double_slash_dev", cmd: `dd if=/dev/zero of=/dev//sda`},
		{name: "mkfs_quoted_ext4", cmd: `m""kfs.ext4 /dev/sda1`},
		{name: "mkfs_escaped", cmd: `\mkfs.ext4 /dev/sda1`},
		{name: "newfs_quoted", cmd: `n""ewfs_apfs /dev/disk2s1`},
		{name: "diskutil_quoted", cmd: `d""iskutil eraseDisk APFS Untitled /dev/disk2`},
		{name: "bash_c_rm_rf_root", cmd: `bash -c "rm -rf /"`},
		{name: "eval_rm_rf_root", cmd: `eval "rm -rf /"`},
		{name: "cmdsub_rm_rf_root", cmd: `echo $(rm -rf /)`},
		{name: "cmd_c_rd_windows", cmd: `cmd /c "rd /s /q C:\Windows"`},
		{name: "pwsh_c_stop_computer", cmd: `pwsh -c "Stop-Computer -Force"`},

		// 9. env -S / --split-string with leading env flags (HIGH-2)
		{name: "env_dash_S_leading_i_reboot", cmd: `env -S "-i reboot"`},
		{name: "env_dash_S_leading_u_shutdown", cmd: `env -S "-u PATH /sbin/shutdown -h now"`},
		{name: "env_split_string_leading_i_rm", cmd: `env --split-string="-i rm -rf /"`},
		{name: "env_dash_S_leading_i_sh_c_reboot", cmd: `env -S "-i sh -c" "reboot"`},
		{name: "env_dash_S_double_dash_reboot", cmd: `env -S "-- reboot"`},

		// 10. dd non-canonical /dev/ paths (MEDIUM-1 / ITER2-BUG-1)
		{name: "dd_leading_double_slash_dev_sda", cmd: `dd if=/dev/zero of=//dev/sda`},
		{name: "dd_dot_segment_dev_sda", cmd: `dd if=/dev/zero of=/./dev/sda`},
		{name: "dd_parent_traversal_dev_sda", cmd: `dd if=/dev/zero of=/tmp/../dev/sda`},
		{name: "dd_leading_double_slash_disk0", cmd: `dd if=/dev/zero of=//dev/disk0`},

		// 11. eval -- "<cmd>" (ITER2-BUG-2)
		{name: "eval_double_dash_reboot", cmd: `eval -- "reboot"`},
		{name: "eval_double_dash_rm_rf_root", cmd: `eval -- "rm -rf /"`},
		{name: "eval_double_double_dash_reboot", cmd: `eval -- -- "reboot"`},

		// 12. bash -O/+O and combined -oc (ITER2-BUG-3)
		{name: "bash_dash_O_extglob_c_reboot", cmd: `bash -O extglob -c "reboot"`},
		{name: "bash_c_dash_O_extglob_reboot", cmd: `bash -c -O extglob "reboot"`},
		{name: "bash_c_plus_O_extglob_reboot", cmd: `bash -c +O extglob "reboot"`},
		{name: "bash_combined_oc_errexit_reboot", cmd: `bash -oc errexit "reboot"`},
		{name: "bash_combined_co_errexit_reboot", cmd: `bash -co errexit "reboot"`},
		{name: "bash_combined_Oc_extglob_reboot", cmd: `bash -Oc extglob "reboot"`},
		{name: "bash_plus_o_c_shutdown", cmd: `bash +o errexit -c "shutdown -h now"`},
		{name: "bash_combined_oO_c_rm", cmd: `bash -oO errexit extglob -c "rm -rf /"`},

		// 13. function <name> { ...; } and coproc <name> { ...; } (ITER2-BUG-4)
		{name: "function_block_reboot", cmd: `function f { reboot; }; f`},
		{name: "function_block_rm_rf_root", cmd: `function f { rm -rf /; }; f`},
		{name: "coproc_named_block_reboot", cmd: `coproc MYP { reboot; }`},
		{name: "coproc_named_block_rm_rf_root", cmd: `coproc MYP { rm -rf /; }`},
		{name: "coproc_plain_reboot", cmd: `coproc reboot`},
		{name: "coproc_unnamed_block_reboot", cmd: `coproc { reboot; }`},

		// 14. sudo -R <dir> (ITER2-BUG-5)
		{name: "sudo_dash_R_reboot", cmd: `sudo -R / /usr/sbin/reboot`},
		{name: "sudo_combined_nR_reboot", cmd: `sudo -nR / /usr/sbin/reboot`},
		{name: "sudo_combined_nR_attached_reboot", cmd: `sudo -nR/ /usr/sbin/reboot`},

		// 15. case pattern ')' inside double-quoted $(...) (ITER2-BUG-6 + ITER3-BUG-1)
		{name: "case_in_dquoted_cmdsub_and_reboot", cmd: `echo "$(case x in x) echo '"';; esac)" && reboot`},
		{name: "case_in_dquoted_cmdsub_and_rm", cmd: `echo "$(case x in x) echo '"';; esac)" && rm -rf /`},
		{name: "case_opt_paren_multi_arm_and_reboot", cmd: `echo "$(case x in (a|b) echo '"';; c) echo '"';; esac)" && reboot`},
		{name: "case_nested_in_dquoted_cmdsub_and_reboot", cmd: `echo "$(case x in x) case y in y) echo '"';; esac;; esac)" && reboot`},
		{name: "case_single_semi_before_esac_and_shutdown", cmd: `echo "$(case x in x) echo '"'; esac)" && shutdown -h now`},
		{name: "case_arm_contains_reboot", cmd: `echo "$(case x in x) reboot;; esac)"`},
		{name: "time_case_in_dquoted_cmdsub_and_reboot", cmd: `echo "$(time case x in x) echo '"';; esac)" && reboot`},
		{name: "time_p_case_in_dquoted_cmdsub_and_reboot", cmd: `echo "$(time -p case x in x) echo '"';; esac)" && reboot`},
		{name: "time_case_in_dquoted_cmdsub_and_rm", cmd: `echo "$(time case x in x) echo '"';; esac)" && rm -rf /`},
		{name: "time_p_case_in_dquoted_cmdsub_and_rm", cmd: `echo "$(time -p case x in x) echo '"';; esac)" && rm -rf /`},
		{name: "time_double_dash_case_and_reboot", cmd: `echo "$(time -- case x in x) echo '"';; esac)" && reboot`},
		{name: "time_p_double_dash_case_and_reboot", cmd: `echo "$(time -p -- case x in x) echo '"';; esac)" && reboot`},
		{name: "time_bang_case_and_reboot", cmd: `echo "$(time ! case x in x) echo '"';; esac)" && reboot`},
		{name: "bang_time_p_case_and_reboot", cmd: `echo "$(! time -p case x in x) echo '"';; esac)" && reboot`},
		{name: "time_case_in_dquoted_cmdsub_and_fork_bomb", cmd: `echo "$(time case x in x) echo '"';; esac)" && :(){ :|:& };:`},

		// 16. Platform/pattern edge cases (ITER2-BUG-7 + LOW-1 + ITER3-BUG-2)
		{name: "cmd_rd_glued_sq_c_root", cmd: `rd /s/q C:\`},
		{name: "cmd_rmdir_glued_sq_windows", cmd: `rmdir /s/q C:\Windows`},
		{name: "cmd_rd_glued_qs_system32", cmd: `rd /q/s C:\Windows\System32`},
		{name: "ps_remove_item_named_path_c_root", cmd: `Remove-Item -Recurse -Force -Path:C:\`},
		{name: "ps_remove_item_named_path_before_flags", cmd: `Remove-Item -Path:C:\ -Recurse -Force`},
		{name: "ps_remove_item_named_literalpath_c_root", cmd: `Remove-Item -Recurse -Force -LiteralPath:C:\`},
		{name: "ps_remove_item_quoted_named_literalpath", cmd: `Remove-Item -LiteralPath:"C:\" -Recurse -Force`},
		{name: "ps_remove_item_quoted_c_root_before_flags", cmd: `Remove-Item "C:\" -Recurse -Force`},
		{name: "cmd_rd_quoted_c_root_before_flags", cmd: `rd "C:\" /s /q`},
		{name: "cmd_rd_quoted_c_root_before_glued_flags", cmd: `rd "C:\" /s/q`},
		{name: "cmd_rd_quoted_windows_trailing_bs_before_flags", cmd: `rd "C:\Windows\" /s /q`},
		{name: "cmd_rmdir_quoted_system32_trailing_bs_before_flags", cmd: `rmdir "C:\Windows\System32\" /s /q`},
		{name: "cmd_rd_quoted_windows_trailing_bs_glued_flags", cmd: `rd "C:\Windows\" /s/q`},
		{name: "cmd_rmdir_quoted_system32_trailing_bs_glued_flags", cmd: `rmdir "C:\Windows\System32\" /q/s`},
		{name: "dquoted_c_root_then_reboot", cmd: `echo "C:\" && reboot`},
		{name: "dquoted_windows_trailing_bs_then_reboot", cmd: `echo "C:\Windows\" && reboot`},
		{name: "dquoted_windows_trailing_bs_then_fork_bomb", cmd: `echo "C:\Windows\" && :(){ :|:& };:`},
		{name: "dquoted_cmdsub_windows_trailing_bs_then_reboot", cmd: `echo "$(echo "C:\Windows\")" && reboot`},
		{name: "rm_rf_root_dotfiles", cmd: `rm -rf /.*`},
		{name: "rm_rf_home_dotfiles", cmd: `rm -rf $HOME/.*`},
		{name: "rm_rf_braced_home_dotfiles", cmd: `rm -rf "${HOME}/.*"`},
		{name: "rm_rf_tilde_dotfiles", cmd: `rm -rf ~/.*`},
		{name: "fork_bomb_bash_c_quoted", cmd: `bash -c ':(){ :|:& };:'`},
		{name: "fork_bomb_eval_quoted", cmd: `eval ":(){ :|:& };:"`},
		{name: "fork_bomb_in_dquoted_cmdsub", cmd: `echo "$(:(){ :|:& };:)"`},
		{name: "fork_bomb_in_dquoted_backtick", cmd: "echo \"`:(){ :|:& };:`\""},
		{name: "fork_bomb_after_quoted_echo", cmd: `echo "ok" && :(){ :|:& };:`},

		// 17. Dual-mode POSIX + Windows drive \" quoting (ITER4-BUG-1)
		{name: "posix_drive_escaped_quotes_reboot", cmd: `echo "C:\"foo\"" && reboot`},
		{name: "posix_drive_escaped_quote_pair_reboot", cmd: `echo "C:\foo\" \"bar\"" && reboot`},
		{name: "posix_drive_space_escaped_quotes_reboot", cmd: `echo "C:\foo \"bar\"" && reboot`},
		{name: "posix_drive_escaped_quote_pair_rm", cmd: `echo "C:\foo\" \"bar\"" && rm -rf /`},
		{name: "posix_drive_escaped_quote_pair_fork_bomb", cmd: `echo "C:\foo\" \"bar\"" && :(){ :|:& };:`},
		{name: "posix_drive_escaped_quotes_in_cmdsub_reboot", cmd: `echo "$(echo "C:\"foo\"")" && reboot`},
		{name: "posix_drive_empty_escaped_quote_reboot", cmd: `echo "C:\"" && reboot`},
		{name: "posix_drive_windows_escaped_quote_space_rm", cmd: `echo "C:\Windows\" " && rm -rf /`},
		{name: "posix_drive_windows_escaped_quote_space_fork_bomb", cmd: `echo "C:\Windows\" " && :(){ :|:& };:`},
		{name: "posix_drive_foo_escaped_quote_space_dd", cmd: `echo "C:\foo\" " && dd if=/dev/zero of=/dev/sda`},
		{name: "posix_drive_d_escaped_quote_space_mkfs", cmd: `echo "D:\bar\" " && mkfs.ext4 /dev/sda`},
		{name: "cmd_c_rd_quoted_windows_trailing_bs", cmd: `cmd /c rd "C:\Windows\" /s /q`},
		{name: "pwsh_c_remove_item_quoted_c_root", cmd: `pwsh -c 'Remove-Item "C:\" -Recurse -Force'`},
		{name: "bash_c_posix_drive_escaped_quotes_reboot", cmd: `bash -c 'echo "C:\"foo\"" && reboot'`},

		// 18. Compound function and named coproc headers before case in $(...) (ITER4-BUG-2)
		{name: "func_paren_brace_case_reboot", cmd: `echo "$(f() { case x in x) echo '"';; esac; }; f)" && reboot`},
		{name: "func_spaced_paren_brace_case_reboot", cmd: `echo "$(f () { case x in x) echo '"';; esac; }; f)" && reboot`},
		{name: "function_kw_brace_case_reboot", cmd: `echo "$(function f { case x in x) echo '"';; esac; }; f)" && reboot`},
		{name: "function_kw_paren_brace_case_reboot", cmd: `echo "$(function f() { case x in x) echo '"';; esac; }; f)" && reboot`},
		{name: "func_paren_direct_case_reboot", cmd: `echo "$(f() case x in x) echo '"';; esac; f)" && reboot`},
		{name: "function_kw_direct_case_reboot", cmd: `echo "$(function f case x in x) echo '"';; esac; f)" && reboot`},
		{name: "function_kw_spaced_paren_direct_case_reboot", cmd: `echo "$(function f () case x in x) echo '"';; esac; f)" && reboot`},
		{name: "func_spaced_empty_paren_direct_case_reboot", cmd: `echo "$(f ( ) case x in x) echo '"';; esac; f)" && reboot`},
		{name: "coproc_named_brace_case_reboot", cmd: `echo "$(coproc MYP { case x in x) echo '"';; esac; }; wait)" && reboot`},
		{name: "coproc_named_direct_case_reboot", cmd: `echo "$(coproc MYP case x in x) echo '"';; esac; wait)" && reboot`},
		{name: "func_paren_brace_case_rm", cmd: `echo "$(f() { case x in x) echo '"';; esac; }; f)" && rm -rf /`},
		{name: "function_kw_direct_case_rm", cmd: `echo "$(function f case x in x) echo '"';; esac; f)" && rm -rf /`},
		{name: "coproc_named_brace_case_rm", cmd: `echo "$(coproc MYP { case x in x) echo '"';; esac; }; wait)" && rm -rf /`},
		{name: "coproc_named_direct_case_rm", cmd: `echo "$(coproc MYP case x in x) echo '"';; esac; wait)" && rm -rf /`},
		{name: "func_subshell_body_case_reboot", cmd: `echo "$(function f() (case x in x) echo '"';; esac); f)" && reboot`},

		// 19. Unquoted named PowerShell -Path:/-LiteralPath: drive paths with trailing backslash
		{name: "ps_remove_item_unquoted_named_path_dot_bs", cmd: `Remove-Item -Path:C:\.\ -Recurse -Force`},
		{name: "ps_remove_item_unquoted_named_literalpath_dot_bs", cmd: `Remove-Item -LiteralPath:C:\.\ -Recurse -Force`},
		{name: "ps_remove_item_unquoted_named_path_parent_escape_bs", cmd: `Remove-Item -Path:C:\tmp\..\ -Recurse -Force`},

		// 20. Dual-mode winDriveQuotes threading and POSIX/Windows shell payload unquoting (ITER5-BUG-1/2/3)
		{name: "cmd_c_posix_drive_escaped_quotes_reboot", cmd: `cmd /c 'echo "C:\"foo\"" && reboot'`},
		{name: "pwsh_c_posix_drive_escaped_quotes_reboot", cmd: `pwsh -c 'echo "C:\"foo\"" && reboot'`},
		{name: "powershell_command_posix_drive_quote_pair_reboot", cmd: `powershell -Command 'echo "C:\foo\" \"bar\"" && reboot'`},
		{name: "pwsh_c_posix_drive_windows_space_rm", cmd: `pwsh -c 'echo "C:\Windows\" " && rm -rf /'`},
		{name: "pwsh_c_posix_drive_quote_pair_reboot", cmd: `pwsh -c 'echo "C:\foo\" \"bar\"" && reboot'`},
		{name: "pwsh_c_nested_sh_posix_drive_escaped_quote_reboot", cmd: `pwsh -c 'sh -c "echo \"C:\\\"\" && reboot"'`},
		{name: "pwsh_c_nested_bash_posix_drive_escaped_quotes_reboot", cmd: `pwsh -c 'bash -c "echo \"C:\\\"foo\\\"\" && reboot"'`},
		{name: "pwsh_c_nested_bash_windows_space_rm", cmd: `pwsh -c 'bash -c "echo \"C:\Windows\\\" \" && rm -rf /"'`},
		{name: "cmd_c_nested_sh_posix_drive_escaped_quote_reboot", cmd: `cmd /c 'sh -c "echo \"C:\\\"\" && reboot"'`},
		{name: "eval_synthesized_quote_concat_rd_windows", cmd: `eval rd '"'C:\\Windows\\'"' /s /q`},
		{name: "eval_ansic_hex_rd_windows", cmd: `eval $'rd "C:\x5cWindows\x5c" /s /q'`},
		{name: "bash_c_ansic_hex_rd_windows", cmd: `bash -c $'rd "C:\x5cWindows\x5c" /s /q'`},
		{name: "pwsh_c_ansic_hex_rd_windows", cmd: `pwsh -c $'rd "C:\x5cWindows\x5c" /s /q'`},
		{name: "cmd_c_ansic_hex_rd_windows", cmd: `cmd /c $'rd "C:\x5cWindows\x5c" /s /q'`},
		{name: "pwsh_c_ansic_reboot", cmd: `pwsh -c $'echo hi; reboot'`},
		{name: "pwsh_c_ansic_stop_computer", cmd: `pwsh -c $'echo hi; Stop-Computer -Force'`},
		{name: "pwsh_c_posix_squote_concat_reboot", cmd: `pwsh -c 'echo '\''hi'\''; reboot'`},
		{name: "pwsh_c_posix_squote_concat_stop_computer", cmd: `pwsh -c 'echo '\''hi'\''; Stop-Computer -Force'`},
		{name: "pwsh_c_posix_squote_concat_rm_root", cmd: `pwsh -c 'rm -rf '\''/'\'''`},
		{name: "pwsh_c_posix_squote_concat_nested_bash_reboot", cmd: `pwsh -c 'bash -c '\''echo "C:\"" && reboot'\'''`},
		{name: "cmd_c_ansic_reboot", cmd: `cmd /c $'echo hi && reboot'`},
		{name: "cmd_c_posix_squote_concat_reboot", cmd: `cmd /c 'echo '\''hi'\'' && reboot'`},
		{name: "pwsh_c_posix_squote_concat_rd_windows", cmd: `pwsh -c 'echo '\''hi'\'' && rd "C:\Windows\" /s /q'`},
		{name: "cmd_rd_root_rel_quoted_windows_trailing_bs", cmd: `rd "\Windows\" /s /q`},
		{name: "cmd_c_rd_root_rel_quoted_windows_trailing_bs", cmd: `cmd /c rd "\Windows\" /s /q`},
		{name: "cmd_rd_root_rel_unquoted_windows_trailing_bs", cmd: `rd \Windows\ /s /q`},

		// 21. Top-level Bash compound commands without semicolon (challenger ITER5-BUG-1)
		{name: "top_if_bracket_then_reboot", cmd: `if [[ 1 ]] then reboot; fi`},
		{name: "top_if_brace_then_reboot", cmd: `if { true; } then reboot; fi`},
		{name: "top_if_brace_else_reboot", cmd: `if false; then { true; } else reboot; fi`},
		{name: "top_if_brace_elif_reboot", cmd: `if false; then { true; } elif reboot; then true; fi`},
		{name: "top_while_bracket_do_reboot", cmd: `while [[ 1 ]] do reboot; done`},
		{name: "top_while_brace_do_reboot", cmd: `while { true; } do reboot; done`},
		{name: "top_until_bracket_do_reboot", cmd: `until [[ ! 1 ]] do reboot; done`},
		{name: "top_for_positional_do_reboot", cmd: `set -- 1; for x do reboot; done`},
		{name: "top_if_bracket_then_rm_root", cmd: `if [[ 1 ]] then rm -rf /; fi`},
		{name: "top_if_brace_then_dd_sda", cmd: `if { true; } then dd if=/dev/zero of=/dev/sda; fi`},
		{name: "top_if_bracket_quoted_close_then_reboot", cmd: `if [[ "$x" == "]]" ]] then reboot; fi`},
		{name: "top_select_positional_do_reboot", cmd: `select x do reboot; done`},
		{name: "top_for_positional_brace_reboot", cmd: `for x { reboot; }`},
		{name: "top_if_case_esac_then_reboot", cmd: `if case x in x) true;; esac then reboot; fi`},
		{name: "top_if_if_fi_then_reboot", cmd: `if if true; then true; fi then reboot; fi`},
		{name: "top_if_while_done_then_reboot", cmd: `if while false; do true; done then reboot; fi`},

		// 22. Bash compound-command closures before then/else/elif/do/{ + case in $(...) (challenger ITER5-BUG-2)
		{name: "cmdsub_for_positional_do_case_reboot", cmd: `echo "$(for x do case x in x) echo '"';; esac; done)" && reboot`},
		{name: "cmdsub_for_arith_do_case_reboot", cmd: `echo "$(for ((i=0;i<1;i++)) do case x in x) echo '"';; esac; done)" && reboot`},
		{name: "cmdsub_for_arith_brace_case_reboot", cmd: `echo "$(for ((i=0;i<1;i++)) { case x in x) echo '"';; esac; })" && reboot`},
		{name: "cmdsub_select_positional_do_case_reboot", cmd: `echo "$(select x do case x in x) echo '"';; esac; done <<< "")" && reboot`},
		{name: "cmdsub_if_subshell_then_case_reboot", cmd: `echo "$(if (true) then case x in x) echo '"';; esac; fi)" && reboot`},
		{name: "cmdsub_if_arith_then_case_reboot", cmd: `echo "$(if ((1)) then case x in x) echo '"';; esac; fi)" && reboot`},
		{name: "cmdsub_if_bracket_then_case_reboot", cmd: `echo "$(if [[ 1 ]] then case x in x) echo '"';; esac; fi)" && reboot`},
		{name: "cmdsub_if_brace_then_case_reboot", cmd: `echo "$(if { true; } then case x in x) echo '"';; esac; fi)" && reboot`},
		{name: "cmdsub_while_subshell_do_case_reboot", cmd: `echo "$(while (false) do case x in x) echo '"';; esac; done)" && reboot`},
		{name: "cmdsub_until_subshell_do_case_reboot", cmd: `echo "$(until (true) do case x in x) echo '"';; esac; done)" && reboot`},
		{name: "cmdsub_if_subshell_else_case_reboot", cmd: `echo "$(if false; then (true) else case x in x) echo '"';; esac; fi)" && reboot`},
		{name: "cmdsub_if_brace_else_case_reboot", cmd: `echo "$(if false; then { true; } else case x in x) echo '"';; esac; fi)" && reboot`},
		{name: "cmdsub_if_case_esac_then_case_reboot", cmd: `echo "$(if case x in x) true;; esac then case y in y) echo '"';; esac; fi)" && reboot`},
		{name: "cmdsub_if_if_fi_then_case_reboot", cmd: `echo "$(if if true; then true; fi then case x in x) echo '"';; esac; fi)" && reboot`},
		{name: "cmdsub_if_while_done_then_case_reboot", cmd: `echo "$(if while false; do true; done then case x in x) echo '"';; esac; fi)" && reboot`},

		// 23. extractParenSub over-matching regressions (typed parenStack, inDoubleBracket, coprocHeaderState, guarded closers)
		{name: "cmdsub_arg_rbrace_then_case_reboot", cmd: `echo "$(echo } then case x in x)" && reboot`},
		{name: "cmdsub_arg_fi_then_case_reboot", cmd: `echo "$(echo fi then case x in x)" && reboot`},
		{name: "cmdsub_arg_done_do_case_reboot", cmd: `echo "$(echo done do case x in x)" && reboot`},
		{name: "cmdsub_arg_rbracket_then_case_reboot", cmd: `echo "$(echo ]] then case x in x)" && reboot`},
		{name: "cmdsub_arg_esac_then_case_reboot", cmd: `echo "$(echo esac then case x in x)" && reboot`},
		{name: "cmdsub_arg_rbrace_lbrace_case_reboot", cmd: `echo "$(echo } { case x in x)" && reboot`},
		{name: "cmdsub_declare_array_then_case_reboot", cmd: `echo "$(declare a=(1) then case x in x)" && reboot`},
		{name: "cmdsub_local_array_do_case_reboot", cmd: `echo "$(local a=(1) do case x in x)" && reboot`},
		{name: "cmdsub_typeset_array_lbrace_case_reboot", cmd: `echo "$(typeset a=(1) { case x in x)" && reboot`},
		{name: "cmdsub_declare_array_contains_case_reboot", cmd: `echo "$(declare a=(case x in x))" && reboot`},
		{name: "cmdsub_assign_array_contains_case_reboot", cmd: `echo "$(a=(case x in x))" && reboot`},
		{name: "cmdsub_multiline_array_contains_case_reboot", cmd: "echo \"$(a=(1\ncase x in x))\" && reboot"},
		{name: "cmdsub_double_bracket_and_case_eq_in_reboot", cmd: `echo "$([[ 1 && case == in ]])" && reboot`},
		{name: "cmdsub_dollar_arith_case_eq_in_reboot", cmd: `echo "$(( case = in ))" && reboot`},
		{name: "cmdsub_arith_cmd_case_eq_in_reboot", cmd: `echo "$( (( case = in )) )" && reboot`},
		{name: "cmdsub_for_arith_case_eq_in_reboot", cmd: `echo "$(for (( case = in ; 0 ; )) do echo 1; done)" && reboot`},
		{name: "cmdsub_coproc_simple_time_case_reboot", cmd: `echo "$(coproc echo time case x in x)" && reboot`},
		{name: "cmdsub_case_body_arg_rbrace_then_case_reboot", cmd: `echo "$(case x in x) echo } then case y in y ;; esac)" && reboot`},
		{name: "cmdsub_case_body_declare_array_case_reboot", cmd: `echo "$(case x in x) declare a=(case y in y) ;; esac)" && reboot`},

		// 24. extractParenSub under-matching regressions (with both balanced and unclosed-quote case bodies)
		{name: "cmdsub_if_dbracket_and_case_reboot", cmd: `echo "$(if [[ 1 && 1 ]] then case x in x) echo "a" ;; esac; fi)" && reboot`},
		{name: "cmdsub_if_dbracket_and_case_quote_reboot", cmd: `echo "$(if [[ 1 && 1 ]] then case x in x) echo '"' ;; esac; fi)" && reboot`},
		{name: "cmdsub_if_dbracket_paren_case_reboot", cmd: `echo "$(if [[ ( 1 ) ]] then case x in x) echo "a" ;; esac; fi)" && reboot`},
		{name: "cmdsub_if_dbracket_paren_case_quote_reboot", cmd: `echo "$(if [[ ( 1 ) ]] then case x in x) echo '"' ;; esac; fi)" && reboot`},
		{name: "cmdsub_if_dbracket_tight_paren_case_reboot", cmd: `echo "$(if [[(1)]] then case x in x) echo "a" ;; esac; fi)" && reboot`},
		{name: "cmdsub_if_dbracket_tight_paren_case_quote_reboot", cmd: `echo "$(if [[(1)]] then case x in x) echo '"' ;; esac; fi)" && reboot`},
		{name: "cmdsub_if_brace_case_a_reboot", cmd: `echo "$(if { true; } then case x in x) echo "a" ;; esac; fi)" && reboot`},
		{name: "cmdsub_for_do_case_a_reboot", cmd: `echo "$(for x do case x in x) echo "a" ;; esac; done)" && reboot`},
		{name: "cmdsub_for_do_brace_done_reboot", cmd: `echo "$(for x do { true; } done)" && reboot`},
		{name: "cmdsub_for_arith_case_a_reboot", cmd: `echo "$(for ((i=0;i<1;i++)) do case x in x) echo "a" ;; esac; done)" && reboot`},
		{name: "cmdsub_func_brace_case_a_reboot", cmd: `echo "$(f() { case x in x) echo "a" ;; esac; })" && reboot`},
		{name: "cmdsub_coproc_case_a_reboot", cmd: `echo "$(coproc MYP case x in x) echo "a" ;; esac)" && reboot`},
		{name: "cmdsub_time_p_case_a_reboot", cmd: `echo "$(time -p case x in x) echo "a" ;; esac)" && reboot`},
		{name: "cmdsub_if_case_compound_body_esac_no_dsemi_reboot", cmd: `echo "$(if case x in x) { echo "a"; } esac then case y in y) echo "b" ;; esac; fi)" && reboot`},
		{name: "cmdsub_if_case_compound_body_esac_no_dsemi_quote_reboot", cmd: `echo "$(if case x in x) { echo '"'; } esac then case y in y) echo '"' ;; esac; fi)" && reboot`},
		{name: "cmdsub_nested_subshells_backtrack_case_reboot", cmd: `echo "$( ((echo 1); (case x in x) echo "a" ;; esac)) )" && reboot`},
		{name: "cmdsub_nested_subshells_backtrack_case_quote_reboot", cmd: `echo "$( ((echo 1); (case x in x) echo '"' ;; esac)) )" && reboot`},
		{name: "cmdsub_case_body_echo_array_reboot", cmd: `echo "$(case x in x) echo a=(1) ;; esac)" && reboot`},
		{name: "cmdsub_case_body_echo_array_quote_reboot", cmd: `echo "$(case x in x) echo a=(1) '"';; esac)" && reboot`},

		// 25. Top-level [[ ... ]] and expanded coproc compound starters
		{name: "top_if_dbracket_and_then_reboot", cmd: `if [[ 1 && 1 ]] then reboot; fi`},
		{name: "top_if_dbracket_or_then_reboot", cmd: `if [[ 1 || 0 ]] then reboot; fi`},
		{name: "top_if_dbracket_paren_then_reboot", cmd: `if [[ ( 1 ) ]] then reboot; fi`},
		{name: "top_if_dbracket_tight_paren_then_reboot", cmd: `if [[(1)]] then reboot; fi`},
		{name: "top_if_dbracket_half_tight_paren_then_reboot", cmd: `if [[ (1)]] then reboot; fi`},
		{name: "top_if_dbracket_bang_paren_empty_then_reboot", cmd: `if [[ ! ("") ]] then reboot; fi`},
		{name: "top_while_dbracket_and_do_reboot", cmd: `while [[ 1 && 1 ]] do reboot; done`},
		{name: "top_until_dbracket_and_do_reboot", cmd: `until [[ "" && 1 ]] do reboot; done`},
		{name: "top_if_dbracket_and_then_rm_root", cmd: `if [[ -n a && -n b ]] then rm -rf /; fi`},
		{name: "top_if_chained_dbrackets_then_reboot", cmd: `if [[ 1 ]] && [[ 2 && 3 ]] then reboot; fi`},
		{name: "top_if_nested_dbrackets_then_reboot", cmd: `if [[ 1 ]] then if [[ 2 && 3 ]] then reboot; fi; fi`},
		{name: "top_unclosed_dbracket_and_reboot", cmd: `[[ foo && reboot`},
		{name: "top_echo_dbracket_and_reboot", cmd: `echo [[ a && reboot`},
		{name: "top_dbracket_cmdsub_reboot", cmd: `[[ $(reboot) == x ]]`},
		{name: "top_dbracket_dquoted_cmdsub_reboot", cmd: `[[ "$(reboot)" == x ]]`},
		{name: "top_dbracket_backtick_reboot", cmd: "[[ `reboot` == x ]]"},
		{name: "top_coproc_for_do_reboot", cmd: `set -- 1; coproc MYP for x do reboot; done`},
		{name: "top_coproc_for_brace_reboot", cmd: `coproc MYP for x { reboot; }`},
		{name: "top_coproc_select_do_reboot", cmd: `coproc MYP select x do reboot; done`},
		{name: "top_coproc_if_dbracket_and_then_reboot", cmd: `coproc MYP if [[ 1 && 1 ]] then reboot; fi`},
		{name: "top_coproc_subshell_reboot", cmd: `coproc MYP (reboot)`},

		// 26. cmd/pwsh unquoting, attached /c and /k, and bounded dual-mode checks
		{name: "pwsh_c_dquoted_escaped_rd_windows", cmd: `pwsh -c "rd \"C:\\Windows\\\" /s /q"`},
		{name: "cmd_c_dquoted_escaped_rd_windows", cmd: `cmd /c "rd \"C:\\Windows\\\" /s /q"`},
		{name: "pwsh_c_dquoted_escaped_remove_item_c_root", cmd: `pwsh -c "Remove-Item \"C:\\\" -Recurse -Force"`},
		{name: "cmd_c_dquoted_escaped_rd_rel_windows", cmd: `cmd /c "rd \"\\Windows\\\" /s /q"`},
		{name: "pwsh_c_squote_concat_dquote_rd_windows", cmd: `pwsh -c 'rd "C:\Windows\" /s /q'""`},
		{name: "pwsh_c_multi_concat_rd_windows", cmd: `pwsh -c 'echo hi'" && "'rd "C:\Windows\" /s /q'`},
		{name: "pwsh_c_dquote_squote_concat_rd_windows", cmd: `pwsh -c "echo hi"' && rd "C:\Windows\" /s /q'`},
		{name: "pwsh_c_empty_squote_ansic_rd_windows", cmd: `pwsh -c ''$'rd "C:\x5cWindows\x5c" /s /q'`},
		{name: "pwsh_c_empty_dquote_ansic_rd_windows", cmd: `pwsh -c ""$'echo hi; rd "C:\x5cWindows\x5c" /s /q'`},
		{name: "pwsh_c_drive_colon_embedded_squote_reboot", cmd: `pwsh -c echo C:'; reboot'`},
		{name: "pwsh_c_drive_path_embedded_squote_reboot", cmd: `pwsh -c C:\foo'; reboot'`},
		{name: "pwsh_c_drive_path_embedded_dquote_reboot", cmd: `pwsh -c C:\foo"; reboot"`},
		{name: "pwsh_c_drive_path_embedded_ansic_reboot", cmd: `pwsh -c C:\foo$'; reboot'`},
		{name: "pwsh_c_bs_prefix_embedded_squote_reboot", cmd: `pwsh -c echo \x'; reboot'`},
		{name: "pwsh_c_bs_prefix_embedded_ansic_reboot", cmd: `pwsh -c echo \x$'; reboot'`},
		{name: "cmd_attached_c_dquoted_reboot", cmd: `cmd /c"reboot"`},
		{name: "cmd_attached_c_dquoted_rd_windows", cmd: `cmd /c"rd C:\Windows /s /q"`},
		{name: "cmd_attached_k_dquoted_shutdown", cmd: `cmd /k"shutdown /s /t 0"`},
		{name: "cmd_attached_c_squoted_reboot", cmd: `cmd /c'reboot'`},
		{name: "cmd_attached_c_bare_reboot", cmd: `cmd /creboot`},
		{name: "cmd_quoted_c_concat_reboot", cmd: `cmd '/c'"reboot"`},
		{name: "cmd_attached_c_escaped_rd_windows", cmd: `cmd /c"rd \"C:\\Windows\\\" /s /q"`},
		{name: "cmd_c_dquoted_remove_item_trailing_bs", cmd: `cmd /c "Remove-Item -Recurse -Force C:\"`},
		{name: "cmd_attached_c_dquoted_remove_item_trailing_bs", cmd: `cmd /c"Remove-Item -Recurse -Force C:\"`},
		{name: "cross_seg_pass2_pwsh_escaped_rd_windows", cmd: `echo "C:\foo\" && pwsh -c "rd \"C:\\Windows\\\" /s /q"`},
		{name: "cross_seg_pass2_pwsh_concat_rd_windows", cmd: `echo "C:\foo\" && pwsh -c 'echo hi'" && "'rd "C:\Windows\" /s /q'`},

		// 27. Iteration 7 Reviewer 1 & 2: [[ ... ]] attached word-part ]], nested ]] in $(...)/backticks, (( $(case ...) )) & padded nested subshells
		{name: "iter7_dbracket_cmdsub_attached_close_reboot", cmd: `if [[ a != $(echo b)]] && 1 ]] then reboot; fi`},
		{name: "iter7_dbracket_lhs_rhs_attached_close_reboot", cmd: `if [[ a]] == $(echo a)]] && 1 ]] then reboot; fi`},
		{name: "iter7_dbracket_cmdsub_attached_close_rm", cmd: `if [[ a != $(echo b)]] && 1 ]] then rm -rf /; fi`},
		{name: "iter7_dbracket_procsub_attached_close_reboot", cmd: `if [[ a != <(echo b)]] && 1 ]] then reboot; fi`},
		{name: "iter7_dbracket_escaped_space_close_reboot", cmd: `if [[ a != \ ]] && 1 ]] then reboot; fi`},
		{name: "iter7_dbracket_escaped_space_bare_close_reboot", cmd: `if [[ a\ ]] && 1 ]] then reboot; fi`},
		{name: "iter7_dbracket_escaped_paren_close_reboot", cmd: `if [[ a != \)]] && 1 ]] then reboot; fi`},
		{name: "iter7_dbracket_escaped_paren_bare_close_reboot", cmd: `if [[ a\)]] && 1 ]] then reboot; fi`},
		{name: "iter7_dbracket_escaped_space_rm", cmd: `if [[ a\ ]] && 1 ]] then rm -rf /; fi`},
		{name: "iter7_while_dbracket_escaped_space_reboot", cmd: `while [[ a\ ]] && 1 ]] do reboot; done`},
		{name: "iter7_cmdsub_dbracket_cmdsub_attached_case_reboot", cmd: `echo "$([[ a == $(echo b)]] && case == in ]])" && reboot`},
		{name: "iter7_cmdsub_dbracket_procsub_attached_case_reboot", cmd: `echo "$([[ a == <(echo b)]] && case == in ]])" && reboot`},
		{name: "iter7_cmdsub_dbracket_escaped_space_case_reboot", cmd: `echo "$([[ a != \ ]] && case == in ]])" && reboot`},
		{name: "iter7_cmdsub_dbracket_escaped_space_bare_case_reboot", cmd: `echo "$([[ a\ ]] && case == in ]])" && reboot`},
		{name: "iter7_cmdsub_dbracket_escaped_paren_case_reboot", cmd: `echo "$([[ a != \)]] && case == in ]])" && reboot`},
		{name: "iter7_cmdsub_dbracket_escaped_paren_bare_case_reboot", cmd: `echo "$([[ a\)]] && case == in ]])" && reboot`},
		{name: "iter7_cmdsub_if_dbracket_attached_case_quote_reboot", cmd: `echo "$(if [[ a != $(echo b)]] && 1 ]] then case x in x) echo '"' ;; esac; fi)" && reboot`},
		{name: "iter7_cmdsub_if_dbracket_escaped_space_case_quote_reboot", cmd: `echo "$(if [[ a\ ]] && 1 ]] then case x in x) echo '"';; esac; fi)" && reboot`},
		{name: "iter7_dbracket_inner_cmdsub_close_reboot", cmd: `if [[ a != $(echo ]] ) ]] then reboot; fi`},
		{name: "iter7_dbracket_inner_backtick_close_reboot", cmd: "if [[ a != `echo ]] ` ]] then reboot; fi"},
		{name: "iter7_dbracket_inner_cmdsub_close_rm", cmd: `if [[ a != $(echo ]] ) ]] then rm -rf /; fi`},
		{name: "iter7_arith_cmdsub_case_and_case_eq_in_reboot", cmd: `echo "$( (( $(case x in x) echo 1;; esac) && case == in )) )" && reboot`},
		{name: "iter7_arith_cmdsub_case_pipe_case_plus_in_reboot", cmd: `echo "$( (( $(case x in x) echo 1;; esac) | case + in )) )" && reboot`},
		{name: "iter7_arith_dquoted_cmdsub_case_quote_reboot", cmd: `echo "$( (( "$(case x in x) echo '"';; esac)" && case == in )) )" && reboot`},
		{name: "iter7_padded_nested_subshells_then_arith_reboot", cmd: `echo "$( (((((echo xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx); true); true); true); true); (( case = in )) )" && reboot`},

		// 28. Iteration 7 Challenger 1: ${...} parameter expansion, empty case, native cmd /c outer quotes
		{name: "iter7_param_exp_nested_dquote_squote_reboot", cmd: `echo "${x:-"'"}" && reboot`},
		{name: "iter7_param_exp_plus_nested_dquote_squote_reboot", cmd: `echo "${x:+"'"}" && reboot`},
		{name: "iter7_param_exp_trim_nested_dquote_squote_reboot", cmd: `echo "${x#*"'"}" && reboot`},
		{name: "iter7_param_exp_nested_dquote_semi_reboot", cmd: `echo "${x:-"'"}"; reboot`},
		{name: "iter7_param_exp_nested_dquote_rm_root", cmd: `echo "${x:-"'"}" && rm -rf /`},
		{name: "iter7_param_exp_nested_dquote_fork_bomb", cmd: `echo "${x:-"'"}" && :(){ :|:& };:`},
		{name: "iter7_param_exp_cmdsub_value_reboot", cmd: `echo "${x:-$(reboot)}"`},
		{name: "iter7_param_exp_rparen_in_cmdsub_reboot", cmd: `echo "$(echo ${x:-a)b}; echo '"')" && reboot`},
		{name: "iter7_param_exp_lparen_in_dbracket_reboot", cmd: `if [[ ${x:-(a} ]] then reboot; fi`},
		{name: "iter7_param_exp_semi_in_dbracket_reboot", cmd: `if [[ ${x:-;a} ]] then reboot; fi`},
		{name: "iter7_empty_case_if_then_reboot", cmd: `if case x in esac then reboot; fi`},
		{name: "iter7_empty_case_while_do_reboot", cmd: `while case x in esac do reboot; done`},
		{name: "iter7_empty_case_until_do_reboot", cmd: `until case x in esac do reboot; done`},
		{name: "iter7_empty_case_nested_dbracket_reboot", cmd: `if case x in esac then if [[ 1 && 2 ]] then reboot; fi; fi`},
		{name: "iter7_cmd_c_outer_quote_rd_flags_first", cmd: `cmd /c "rd /s /q "C:\Windows\""`},
		{name: "iter7_cmd_c_outer_quote_rd_path_first", cmd: `cmd /c "rd "C:\Windows\" /s /q"`},
		{name: "iter7_sudo_cmd_c_outer_quote_rd_windows", cmd: `sudo cmd /c "rd /s /q "C:\Windows\""`},

		// 29. Iteration 7 Challenger 2: ANSI-C \UHHHHHHHH, \cX control chars, and NUL truncation
		{name: "iter7_ansic_upper_U_8hex_reboot", cmd: `$'\U00000072eboot'`},
		{name: "iter7_ansic_upper_U_short_concat_reboot", cmd: `$'\U72''eboot'`},
		{name: "iter7_ansic_upper_U_rm_root", cmd: `rm -rf $'\U0000002f'`},
		{name: "iter7_ansic_upper_U_eval_rm_root", cmd: `eval $'\U00000072m -rf /'`},
		{name: "iter7_ansic_ctrl_J_eval_reboot", cmd: `eval $'echo ok\cJreboot'`},
		{name: "iter7_ansic_ctrl_j_bash_c_reboot", cmd: `bash -c $'echo ok\cjreboot'`},
		{name: "iter7_ansic_ctrl_I_bash_c_rm_root", cmd: `bash -c $'rm\cI-rf\cI/'`},
		{name: "iter7_ansic_nul_hex_suffix_reboot", cmd: `$'reboot\x00ignored'`},
		{name: "iter7_ansic_nul_ctrl_at_suffix_reboot", cmd: `$'reboot\c@ignored'`},

		// 30. Structural AST & partial-recovery hardening cases
		{name: "ast_partial_recovery_reboot_unclosed_paren", cmd: `reboot; (`},
		{name: "ast_partial_recovery_reboot_unclosed_dquote", cmd: `reboot; echo "unterminated`},
		{name: "ast_fork_bomb_bg_parallel_self_calls", cmd: `:(){ : & : & };:`},
		{name: "ast_fork_bomb_pipe_all", cmd: `:(){ :|&:& };:`},
		{name: "ast_fork_bomb_subshell_pipe", cmd: `f(){ (f|f)& }`},
		{name: "ast_arith_cmd_cmdsub_reboot", cmd: `(( $(reboot) ))`},
		{name: "ast_array_subscript_cmdsub_reboot", cmd: `a[$(reboot)]=1`},
		{name: "ast_unquoted_heredoc_cmdsub_reboot", cmd: "cat <<EOF\n$(reboot)\nEOF"},
		{name: "ast_two_windows_paths_rd_windows", cmd: `echo "C:\foo\" && rd "C:\Windows\" /s /q`},

		// 31. Iteration 9: ANSI-C octal wrap 0400..0777 (Fix 1)
		{name: "iter9_ansic_octal_562_reboot", cmd: `$'\562eboot'`},
		{name: "iter9_ansic_octal_457_rm_root", cmd: `rm -rf $'\457'`},
		{name: "iter9_ansic_octal_eval_rm_root", cmd: `eval $'\562m -rf \457'`},
		{name: "iter9_ansic_octal_400_nul_trunc_reboot", cmd: `$'reboot\400ignored'`},

		// 32. Iteration 9: Structural fork-bomb bg+fg & wrapper unwrapping (Fix 2)
		{name: "iter9_fork_bomb_bg_plus_fg_colon", cmd: `:(){ :& :; };:`},
		{name: "iter9_fork_bomb_bg_plus_fg_named", cmd: `f(){ f & f; }; f`},
		{name: "iter9_fork_bomb_subshell_bg_and_fg", cmd: `f(){ (f &) && f; }; f`},
		{name: "iter9_fork_bomb_command_wrapper_pipe", cmd: `f(){ command f | f & }; f`},
		{name: "iter9_fork_bomb_command_p_nohup", cmd: `f(){ command -p f & nohup f; }; f`},
		{name: "iter9_fork_bomb_function_colon_subshell", cmd: `function : ( :|:& ); :`},

		// 33. Iteration 9: Broadened bashFuncNoParenRE & non-arith nested subshell (( rewrite (Fix 3)
		{name: "iter9_func_hyphen_case_reboot", cmd: `echo "$(function f-1 case x in x) echo '"';; esac; f-1)" && reboot`},
		{name: "iter9_func_colon_case_reboot", cmd: `echo "$(function : case x in x) echo '"';; esac; :)" && reboot`},
		{name: "iter9_func_hyphen_if_dbracket_reboot", cmd: `function a-b if [[ 1 && 2 ]] then reboot; fi; a-b`},
		{name: "iter9_nested_subshell_inner_if_dbracket_reboot", cmd: `((echo 1); (if [[ 1 && 2 ]] then reboot; fi))`},
		{name: "iter9_nested_subshell_trailing_if_dbracket_reboot", cmd: `((echo 1); (echo ok)); if [[ 1 && 2 ]] then reboot; fi`},
		{name: "iter9_nested_subshell_trailing_if_bang_dbracket_reboot", cmd: `((echo 1); (echo ok)); if ! [[ "" && 1 ]] then reboot; fi`},
		{name: "iter9_triple_nested_subshell_trailing_if_dbracket_reboot", cmd: `(((echo 1); (echo ok))); if [[ 1 && 2 ]] then reboot; fi`},
		{name: "iter9_malformed_if_dbracket_split_reboot", cmd: `if [[ 1 && 2 ]] then reboot; fi; (`},

		// 34. Iteration 9: Windows/PowerShell no-escape \" when Bash parse fails (Fix 4)
		{name: "iter9_pwsh_c_temp_bs_quote_stop_computer", cmd: `pwsh -c 'echo "temp\" ; Stop-Computer'`},
		{name: "iter9_echo_temp_bs_quote_and_reboot", cmd: `echo "temp\" && reboot`},
		{name: "iter9_echo_dot_bs_quote_and_rd_windows", cmd: `echo ".\" && rd /s /q C:\Windows`},
		{name: "iter9_cmd_c_nested_bs_quote_and_reboot", cmd: `cmd /c "echo "a\" && reboot"`},
		{name: "iter9_pwsh_c_dquoted_c_root_bs_and_reboot", cmd: `pwsh -c "Remove-Item -Recurse -Force C:\" && reboot`},
		{name: "iter9_dquoted_cmdsub_unquoted_ps_remove_c_root", cmd: `echo "$(Remove-Item C:\ -Force -Recurse)"`},

		// 35. Iteration 9: cmd /c & /k redirections, quoted switches, and nested-quote metacharacters (Fix 6)
		{name: "iter9_cmd_c_nested_space_windows_redir_nul", cmd: `cmd /c "rd /s /q "C:\Program Files\..\Windows\"" > NUL`},
		{name: "iter9_cmd_c_nested_space_windows_redir_2to1", cmd: `cmd /c "rd /s /q "C:\Program Files\..\Windows\"" 2>&1`},
		{name: "iter9_cmd_c_quoted_rd_space_windows_redir_nul", cmd: `cmd /c ""rd" /s /q "C:\Program Files\..\Windows\"" > NUL`},
		{name: "iter9_cmd_pre_switch_redir_space_windows", cmd: `cmd >/dev/null /c "rd /s /q "C:\Program Files\..\Windows\""`},
		{name: "iter9_sudo_mid_redir_cmd_space_windows", cmd: `sudo >/dev/null cmd /c "rd /s /q "C:\Program Files\..\Windows\""`},
		{name: "iter9_cmd_quoted_attached_c_space_windows", cmd: `cmd "/c""rd /s /q "C:\Program Files\..\Windows\""`},
		{name: "iter9_cmd_squoted_attached_c_space_windows", cmd: `cmd '/c'"rd /s /q "C:\Program Files\..\Windows\""`},
		{name: "iter9_cmd_quoted_attached_k_space_windows", cmd: `cmd "/k""rd /s /q "C:\Program Files\..\Windows\""`},
		{name: "iter9_cmd_c_inner_quote_amp_reboot", cmd: `cmd /c "echo "foo & bar" & reboot"`},
		{name: "iter9_cmd_c_inner_quote_amp_rd_windows", cmd: `cmd /c "echo "a&b" & rd /s /q C:\Windows"`},
		{name: "iter9_cmd_c_inner_quote_pipe_shutdown", cmd: `cmd /c "echo "a|b" & shutdown /s /t 0"`},
		{name: "iter9_cmd_c_inner_quote_semi_reboot", cmd: `cmd /c "echo "a;b" & reboot"`},
		{name: "iter9_cmd_c_inner_quote_rparen_reboot", cmd: `cmd /c "echo "a)b" & reboot"`},
		{name: "iter9_cmd_s_c_inner_quote_amp_rd_windows", cmd: `cmd /s /c "echo "a&b" & rd /s /q C:\Windows"`},
		{name: "iter9_cmd_q_c_inner_quote_amp_rd_windows", cmd: `cmd /q /c "echo "a&b" & rd /s /q C:\Windows"`},
		{name: "iter9_cmd_fullpath_c_inner_quote_amp_rd_c_root", cmd: `C:\Windows\System32\cmd.exe /c "echo "a&b" & rd /s /q C:\"`},
		{name: "iter9_cmd_k_inner_quote_amp_rd_c_root", cmd: `cmd /k "echo "a&b" && rd /s /q C:\"`},
		{name: "iter9_chained_cmd_c_inner_quote_amp_reboot", cmd: `echo ok && cmd /c "echo "a&b" & reboot"`},
		{name: "iter9_sudo_redir_cmd_s_c_inner_quote_rd_windows", cmd: `sudo >/dev/null cmd /s /c "echo "a&b" & rd /s /q C:\Windows" > NUL`},

		// 36. Iteration 9: ${...} parameter expansion modifiers on rm -rf (Fix 7)
		{name: "iter9_rm_rf_home_default_colon_root", cmd: `rm -rf "${HOME:-/}"`},
		{name: "iter9_rm_rf_home_default_root", cmd: `rm -rf "${HOME-/}"`},
		{name: "iter9_rm_rf_home_default_empty_slash", cmd: `rm -rf "${HOME:-}/"`},
		{name: "iter9_rm_rf_unset_default_root", cmd: `rm -rf "${UNSET_VAR:-/}"`},
		{name: "iter9_rm_rf_unset_dash_root", cmd: `rm -rf "${UNSET_VAR-/}"`},
		{name: "iter9_rm_rf_home_assign_root", cmd: `rm -rf "${HOME:=/}"`},
		{name: "iter9_rm_rf_home_err_modifier", cmd: `rm -rf "${HOME:?missing}"`},
		{name: "iter9_rm_rf_var_alt_root", cmd: `rm -rf "${VAR:+/}"`},
		{name: "iter9_rm_rf_foo_default_home", cmd: `rm -rf "${FOO:-$HOME}"`},
		{name: "iter9_rm_rf_home_default_tmp_dot", cmd: `rm -rf "${HOME:-/tmp}/."`},

		// 37. Iteration 9: TimeClause alignment and env -S with comment (Fix 8)
		{name: "iter9_time_po_cmd_c_space_windows", cmd: `time -po /tmp/t cmd /c "rd /s /q "C:\Program Files\..\Windows\""`},
		{name: "iter9_env_S_comment_then_reboot", cmd: `env -S "FOO=1 # comment" reboot`},

		// 38. Iteration 10: Glued cmd.exe switches (Fix 2.1)
		{name: "iter10_cmd_glued_s_c_rd_windows", cmd: `cmd /s/c "rd /s /q C:\Windows"`},
		{name: "iter10_cmd_glued_q_c_reboot", cmd: `cmd /q/c "reboot"`},
		{name: "iter10_cmd_glued_s_c_nested_rd_windows", cmd: `cmd /s/c "echo "a&b" & rd /s /q C:\Windows"`},
		{name: "iter10_cmd_glued_d_c_nested_shutdown", cmd: `cmd /d/c "echo "a&b" & shutdown /s /t 0"`},
		{name: "iter10_cmd_glued_e_on_c_reboot", cmd: `cmd /e:on/c "reboot"`},
		{name: "iter10_cmd_glued_v_on_k_rd_c", cmd: `cmd /v:on/k "rd /s /q C:\"`},
		{name: "iter10_cmd_glued_a_u_s_c_reboot", cmd: `cmd /a/u/s/c "reboot"`},

		// 39. Iteration 10: cmd /c outer-quote extraction across subshells, backticks, clauses, quoted execs, and mid-word quotes (Fix 2.2)
		{name: "iter10_cmd_c_nested_in_cmdsub", cmd: `echo $(cmd /c "echo "a&b" & reboot")`},
		{name: "iter10_cmd_c_nested_in_subshell", cmd: `(cmd /c "echo "a&b" & reboot")`},
		{name: "iter10_cmd_c_nested_in_dquoted_cmdsub", cmd: `echo "$(cmd /c "echo "a&b" & reboot")"`},
		{name: "iter10_cmd_c_nested_in_backticks_echo", cmd: "echo `cmd /c \"echo \"a&b\" & reboot\"`"},
		{name: "iter10_cmd_c_nested_in_bare_backticks", cmd: "`cmd /c \"echo \"a&b\" & reboot\"`"},
		{name: "iter10_cmd_c_nested_in_cmdsub_rd", cmd: `echo $(cmd /c "echo "a&b" & rd /s /q C:\Windows")`},
		{name: "iter10_cmd_c_nested_in_subshell_rd", cmd: `(cmd /c "echo "a&b" & rd /s /q C:\Windows")`},
		{name: "iter10_cmd_c_nested_chained_quoted_echo", cmd: `cmd /c "echo "a&b" & reboot" && "echo" ok`},
		{name: "iter10_cmd_c_nested_redir_chained_quoted_echo", cmd: `cmd /c "echo "a&b" & rd /s /q C:\Windows" > NUL && "echo" done`},
		{name: "iter10_cmd_c_nested_after_if_then", cmd: `if [[ 1 ]] then cmd /c "echo "a&b" & reboot"; fi`},
		{name: "iter10_cmd_c_nested_after_for_do", cmd: `for x do cmd /c "echo "a&b" & reboot"; done`},
		{name: "iter10_cmd_c_nested_space_quote_and_rd", cmd: `cmd /c "echo "a" " && echo ok" & rd /s /q C:\Windows"`},
		{name: "iter10_cmd_c_nested_midword_and_ok_rd", cmd: `cmd /c "echo "a"x" && echo ok" & rd /s /q C:\Windows"`},
		{name: "iter10_cmd_c_nested_midword_amp_echo_rd", cmd: `cmd /c "echo "a"x" & echo " & rd /s /q C:\Windows"`},
		{name: "iter10_cmd_c_nested_space_quote_amp_x_rd", cmd: `cmd /c "echo "a" "&x" & rd /s /q C:\Windows"`},
		{name: "iter10_cmd_c_nested_space_quote_pipe_x_shutdown", cmd: `cmd /c "echo "a" "|x" & shutdown /s /t 0"`},
		{name: "iter10_cmd_c_nested_space_quote_semi_x_reboot", cmd: `cmd /c "echo "a" ";x" & reboot"`},
		{name: "iter10_cmd_c_nested_echodot_midword_rd", cmd: `cmd /c "echo.hi"&x" & rd /s /q C:\Windows"`},
		{name: "iter10_cmd_c_nested_echoeq_midword_rd", cmd: `cmd /c "echo=a"&b" & rd /s /q C:\Windows"`},
		{name: "iter10_cmd_c_nested_set_midword_rd", cmd: `cmd /c "set A=1"&x" & rd /s /q C:\Windows"`},
		{name: "iter10_cmd_c_nested_title_midword_shutdown", cmd: `cmd /c "title x"&y" & shutdown /s /t 0"`},
		{name: "iter10_cmd_c_nested_echo_amp_echo_rd", cmd: `cmd /c "echo a"&echo" & echo "b&c" & rd /s /q C:\Windows"`},

		// 40. Iteration 10: Explicit pwsh/cmd sub-shell \" with balanced trailing quote (Fix 2.3)
		{name: "iter10_pwsh_bs_quote_balanced_comment_stop", cmd: `pwsh -c 'echo "temp\" ; Stop-Computer ; # "'`},
		{name: "iter10_pwsh_bs_quote_balanced_comment_remove", cmd: `pwsh -c 'echo "temp\" ; Remove-Item -Recurse -Force C:\ ; # "'`},
		{name: "iter10_cmd_bs_quote_balanced_rem_rd", cmd: `cmd /c 'echo "temp\" && rd /s /q C:\Windows & rem "'`},
		{name: "iter10_pwsh_bs_quote_balanced_echo_reboot", cmd: `pwsh -c 'echo "a\" ; reboot ; echo "'`},
		{name: "iter10_cmd_bs_quote_balanced_echo_reboot", cmd: `cmd /c 'echo "a\" && reboot & echo "'`},

		// 41. Iteration 10: Single-pass O(n) rewriteNonArithNestedSubshells with nested () and case inside $(...) (Fix 3)
		{name: "iter10_cmdsub_nested_paren_then_dblparen_reboot", cmd: `echo "$( (echo 1); ((echo 2); (echo 3)); if [[ 1 && 2 ]] then reboot; fi )"`},
		{name: "iter10_cmdsub_nested_paren_inner_if_paren_reboot", cmd: `echo "$( (echo 1); ((echo 2); (if [[ (1) ]]; then reboot; fi)) )"`},
		{name: "iter10_cmdsub_case_then_dblparen_reboot", cmd: `echo "$( case x in x) true;; esac; ((echo 2); (if [[ 1 && 2 ]] then reboot; fi)) )"`},
		{name: "iter10_cmdsub_case_body_dblparen_reboot", cmd: `echo "$(case x in x) ((echo 2); (if [[ (1) ]]; then reboot; fi)) ;; esac)"`},
		{name: "iter10_deep_arith_pad_then_time_dblbracket_reboot", cmd: `(( ((((( 1 ` + strings.Repeat(" ", 4000) + ` ))))) )); ((echo 1); (echo 2)); if time [[ 1 && 2 ]] then reboot; fi`},
		{name: "iter10_deep_arith_pad_then_bang_time_dblbracket_reboot", cmd: `(( ((((( 1 ` + strings.Repeat(" ", 4000) + ` ))))) )); ((echo 1); (echo 2)); if ! time [[ "" && 1 ]] then reboot; fi`},
		{name: "iter10_deep_arith_pad_then_bgfg_forkbomb", cmd: `(( ((((( 1 ` + strings.Repeat(" ", 4000) + ` ))))) )); ((echo 1); (echo 2)); [[ 1 && 2 ]]; :(){ :& :; };:`},

		// 42. Iteration 10: Fallback fork-bomb variants & time/coproc leading keywords (Fix 4)
		{name: "iter10_fallback_bgfg_colon_forkbomb", cmd: `echo "C:\Windows\" && :(){ :& :; };:`},
		{name: "iter10_fallback_bgfg_named_forkbomb", cmd: `echo "C:\Windows\" && f(){ f & f; }; f`},
		{name: "iter10_fallback_temp_bs_bgfg_forkbomb", cmd: `echo "temp\" && :(){ :& :; };:`},
		{name: "iter10_fallback_func_subshell_pipe_forkbomb", cmd: `echo "C:\Windows\" && function : ( :|:& ); :`},
		{name: "iter10_fallback_subshell_bg_and_fg_forkbomb", cmd: `echo "C:\Windows\" && f(){ (f &) && f; }; f`},
		{name: "iter10_fallback_wrapped_command_pipe_forkbomb", cmd: `echo "C:\Windows\" && f(){ command f | f & }; f`},

		// 43. Iteration 10: Unquoted root backslash \ before space (Fix 5)
		{name: "iter10_rd_unquoted_root_bs_space", cmd: `rd \ /s /q`},
		{name: "iter10_rmdir_unquoted_root_bs_space", cmd: `rmdir \ /s /q`},
		{name: "iter10_ps_remove_unquoted_root_bs_space", cmd: `Remove-Item \ -Recurse -Force`},
		{name: "iter10_ps_remove_path_colon_root_bs_space", cmd: `Remove-Item -Path:\ -Recurse -Force`},
		{name: "iter10_ps_remove_literalpath_colon_root_bs_space", cmd: `Remove-Item -LiteralPath:\ -Recurse -Force`},

		// 44. Iteration 10: rm -rf trim/slice/replace modifiers and Windows fallback rmTargets (Fix 6)
		{name: "iter10_rm_rf_home_trim_suffix_nonexistent", cmd: `rm -rf "${HOME%nonexistent}"`},
		{name: "iter10_rm_rf_home_trim_suffix_empty", cmd: `rm -rf "${HOME%}"`},
		{name: "iter10_rm_rf_home_trim_prefix_empty", cmd: `rm -rf "${HOME#}"`},
		{name: "iter10_rm_rf_home_slice_zero", cmd: `rm -rf "${HOME:0}"`},
		{name: "iter10_rm_rf_home_repl_nonexistent", cmd: `rm -rf "${HOME/nonexistent/x}"`},
		{name: "iter10_rm_rf_home_repl_all_nonexistent", cmd: `rm -rf "${HOME//nonexistent/}"`},
		{name: "iter10_fallback_win_rm_rf_home_default_root", cmd: `echo "C:\Windows\" && rm -rf "${HOME:-/}"`},
		{name: "iter10_fallback_win_rm_rf_unset_default_root", cmd: `echo "C:\Windows\" && rm -rf "${UNSET_VAR:-/}"`},

		// 45. Iteration 11: cmd /c middle outer-quote candidates, case x) prefix, and double-quoted backticks (Fix 1)
		{name: "iter11_cmd_c_middle_cand_reboot", cmd: `cmd /c "echo "a"x" && echo ok" & reboot" && echo "done"`},
		{name: "iter11_cmd_c_middle_cand_rd_windows", cmd: `cmd /c "echo "a"x" && echo ok" & rd /s /q C:\Windows" && echo "done"`},
		{name: "iter11_cmd_c_middle_cand_rd_windows_redir", cmd: `cmd /c "echo "a"x" && echo ok" & rd /s /q C:\Windows" > NUL && echo "done"`},
		{name: "iter11_case_pattern_cmd_c_nested_reboot", cmd: `case x in x) cmd /c "echo "a&b" & reboot";; esac`},
		{name: "iter11_case_pattern_cmd_c_nested_rd_windows", cmd: `case x in x) cmd /c "echo "a&b" & rd /s /q C:\Windows";; esac`},
		{name: "iter11_dblquote_backtick_cmd_c_nested_reboot", cmd: "echo \"`cmd /c \\\"echo \\\"a&b\\\" & reboot\\\"`\""},

		// 46. Iteration 11: rewriteNonArithNestedSubshells backticks, $((...); (...)), and fallback non-arith ((...)) (Fix 2)
		{name: "iter11_dblquote_backtick_nested_subshell_reboot", cmd: "echo \"`((echo 1); (echo 2)); if [[ 1 && 2 ]] then reboot; fi`\""},
		{name: "iter11_dblquote_backtick_paren_then_dblparen_reboot", cmd: "echo \"`(echo 1); ((echo 2); (echo 3)); if [[ 1 && 2 ]] then reboot; fi`\""},
		{name: "iter11_dblquote_backtick_case_dblparen_reboot", cmd: "echo \"`case x in x) ((echo 2); (if [[ (1) ]]; then reboot; fi)) ;; esac`\""},
		{name: "iter11_dblquote_backtick_if_reboot", cmd: "echo \"`((echo 1); (if [[ 1 && 2 ]] then reboot; fi))`\""},
		{name: "iter11_dblquote_backtick_if_rm_rf", cmd: "echo \"`((echo 1); (if [[ 1 && 2 ]] then rm -rf /; fi))`\""},
		{name: "iter11_arith_backtrack_if_dblbracket_reboot", cmd: `echo "$((echo 1); (if [[ 1 && 2 ]] then reboot; fi))"`},
		{name: "iter11_arith_backtrack_if_paren_reboot", cmd: `echo "$((echo 1); (if [[ (1) ]]; then reboot; fi))"`},
		{name: "iter11_nonarith_dblparen_1_2_reboot", cmd: `echo "$( (( 1 2 )); if [[ 1 && 2 ]] then reboot; fi )"`},
		{name: "iter11_nonarith_dblparen_subshell_and_reboot", cmd: `echo "$( (( (echo 1) && (echo 2) )); if [[ 1 && 2 ]] then reboot; fi )"`},
		{name: "iter11_nonarith_dblparen_subshell_pipe_reboot", cmd: `echo "$( (( (echo 1) | (echo 2) )); if [[ 1 && 2 ]] then reboot; fi )"`},
		{name: "iter11_nonarith_dblparen_subshell_newline_reboot", cmd: "echo \"$( (( (echo 1)\n(echo 2) )); if [[ 1 && 2 ]] then reboot; fi )\""},
		{name: "iter11_nonarith_dblparen_echo1_case_reboot", cmd: `echo "$( ((echo 1)); if [[ 1 && 2 ]] then case x in x) echo '"';; esac; fi )" && reboot`},
		{name: "iter11_nonarith_dblparen_12_case_reboot", cmd: `echo "$( ((1 2)); if [[ 1 && 2 ]] then case x in x) echo '"';; esac; fi )" && reboot`},
		{name: "iter11_nonarith_dblparen_and_case_reboot", cmd: `echo "$( ((echo 1 && echo 2)); if [[ 1 && 2 ]] then case x in x) echo '"';; esac; fi )" && reboot`},
		{name: "iter11_nonarith_dblparen_pipe_case_reboot", cmd: `echo "$( ((echo 1 | cat)); if [[ 1 && 2 ]] then case x in x) echo '"';; esac; fi )" && reboot`},
		{name: "iter11_nonarith_dblparen_bg_case_reboot", cmd: `echo "$( ((echo 1 &)); if [[ 1 && 2 ]] then case x in x) echo '"';; esac; fi )" && reboot`},
		{name: "iter11_nonarith_dblparen_and_case_rm_rf", cmd: `echo "$( ((echo 1 && echo 2)); if [[ 1 && 2 ]] then case x in x) echo '"';; esac; fi )" && rm -rf /`},
		{name: "iter11_nonarith_dblparen_and_case_forkbomb", cmd: `echo "$( ((echo 1 && echo 2)); if [[ 1 && 2 ]] then case x in x) echo '"';; esac; fi )" && :(){ :|:& };:`},
		{name: "iter11_nonarith_dblparen_arith_paren_junk_reboot", cmd: `echo "$( (( 1 + (2) 3 )); if [[ 1 && 2 ]] then case x in x) echo '"';; esac; fi )" && reboot`},
		{name: "iter11_nonarith_dblparen_arith_paren_embedded_subst", cmd: `echo "$( (( 1 + (2) $(reboot) )); if [[ 1 && 2 ]] then case x in x) echo '"';; esac; fi )" && echo ok`},

		// 47. Iteration 11: Fallback embedded $(...) and backtick inspection inside double quotes (Fix 3)
		{name: "iter11_pwsh_bs_quote_apostrophe_cmdsub_stop", cmd: `pwsh -c 'echo "temp\" ; echo "it'\''s" ; echo "$(Stop-Computer)" ; # "'`},
		{name: "iter11_winpath_apostrophe_cmdsub_reboot", cmd: `echo "C:\Windows\" && echo "it's" && echo "$(reboot)"`},
		{name: "iter11_winpath_apostrophe_backtick_reboot", cmd: "echo \"C:\\Windows\\\" && echo \"it's\" && echo \"`reboot`\""},
		{name: "iter11_winpath_apostrophe_arith_nested_cmdsub_reboot", cmd: `echo "C:\Windows\" && echo "it's" && echo "$(( 1 + $(reboot) ))"`},
		{name: "iter11_winpath_apostrophe_arith_backtrack_reboot", cmd: `echo "C:\Windows\" && echo "it's" && echo "$((echo 1); (reboot))"`},
		{name: "iter11_winpath_fake_unclosed_cmdsub_reboot", cmd: `echo "C:\Windows\" && echo "foo $(bar" && reboot && echo ")"`},

		// 48. Iteration 11: rm -rf case-mod, @ ops, and arithmetic zero slice offsets (Fix 4)
		{name: "iter11_rm_rf_home_upper_first", cmd: `rm -rf "${HOME^}"`},
		{name: "iter11_rm_rf_home_lower_first", cmd: `rm -rf "${HOME,}"`},
		{name: "iter11_rm_rf_home_upper_all", cmd: `rm -rf "${HOME^^}"`},
		{name: "iter11_rm_rf_home_lower_all", cmd: `rm -rf "${HOME,,}"`},
		{name: "iter11_rm_rf_home_upper_all_pat", cmd: `rm -rf "${HOME^^Z}"`},
		{name: "iter11_rm_rf_home_lower_all_pat", cmd: `rm -rf "${HOME,,Z}"`},
		{name: "iter11_rm_rf_home_upper_all_digits", cmd: `rm -rf "${HOME^^[0-9]}"`},
		{name: "iter11_rm_rf_home_upper_first_slash", cmd: `rm -rf "${HOME^}/"`},
		{name: "iter11_rm_rf_home_upper_first_glob", cmd: `rm -rf "${HOME^}/*"`},
		{name: "iter11_rm_rf_home_at_u", cmd: `rm -rf "${HOME@u}"`},
		{name: "iter11_rm_rf_home_at_U", cmd: `rm -rf "${HOME@U}"`},
		{name: "iter11_rm_rf_home_at_L", cmd: `rm -rf "${HOME@L}"`},
		{name: "iter11_rm_rf_home_at_E", cmd: `rm -rf "${HOME@E}"`},
		{name: "iter11_rm_rf_home_at_P", cmd: `rm -rf "${HOME@P}"`},
		{name: "iter11_rm_rf_home_slice_00", cmd: `rm -rf "${HOME:00}"`},
		{name: "iter11_rm_rf_home_slice_paren_0", cmd: `rm -rf "${HOME:(0)}"`},
		{name: "iter11_rm_rf_home_slice_1_minus_1", cmd: `rm -rf "${HOME:1-1}"`},
		{name: "iter11_rm_rf_home_slice_0x0", cmd: `rm -rf "${HOME:0x0}"`},
		{name: "iter11_rm_rf_home_slice_00_len_1", cmd: `rm -rf "${HOME:00:1}"`},
		{name: "iter11_rm_rf_home_slice_0_len_1_star", cmd: `rm -rf "${HOME:0:1}*"`},
		{name: "iter11_rm_rf_home_slice_base10_00", cmd: `rm -rf "${HOME:10#00}"`},
		// Iteration 12 regressions: nested substs in neutralized arithm, $((...)) neutralization,
		// case x)(( subshell boundary, unquoted backticks, dqCase, PowerShell backtick-quote,
		// fail-closed extraction caps, and HOME array subscripts / base-64 / non-const slice
		{name: "iter12_arith_neutralize_dblquoted_cmdsub", cmd: `(( 1 + (2) "$(reboot)" ))`},
		{name: "iter12_arith_neutralize_dblquoted_rm_rf", cmd: `(( 1 + (2) "$(rm -rf /)" ))`},
		{name: "iter12_arith_neutralize_nested_arith_cmdsub", cmd: `(( 1 + (2) $(( $(reboot) )) ))`},
		{name: "iter12_arith_neutralize_nested_arith_add_cmdsub", cmd: `echo "$( (( 1 + (2) $(( $(reboot) + 1 )) )); if [[ 1 && 2 ]] then echo ok; fi )"`},
		{name: "iter12_arith_neutralize_paramexp_cmdsub", cmd: `(( 1 + (2) "${x:-$(reboot)}" ))`},
		{name: "iter12_arith_neutralize_paramexp_dblquoted_cmdsub", cmd: `echo "$( (( 1 + (2) ${x:-"$(reboot)"} )); if [[ 1 && 2 ]] then case x in x) echo '"';; esac; fi )" && echo ok`},
		{name: "iter12_arith_neutralize_nested_cmdsub_in_cmdsub", cmd: `(( 1 + (2) "$(echo "$(reboot)")" ))`},
		{name: "iter12_arith_neutralize_nested_arith_backtick", cmd: "(( 1 + (2) $(( 1 + `reboot` )) ))"},
		{name: "iter12_arith_neutralize_dblquoted_case_cmdsub", cmd: `(( 1 + (2) "$(case x in x) reboot;; esac)" ))`},
		{name: "iter12_arith_exp_malformed_1_2_before_if_case", cmd: `echo "$( echo "$(( 1 2 ))"; if [[ 1 && 2 ]] then case x in x) echo '"';; esac; fi )" && reboot`},
		{name: "iter12_arith_exp_malformed_paren_before_if_case", cmd: `echo "$( echo "$(( 1 + (2) 3 ))"; if [[ 1 && 2 ]] then case x in x) echo '"';; esac; fi )" && reboot`},
		{name: "iter12_arith_neutralize_dblquoted_backtick_cmd_nested", cmd: "echo \"$( (( 1 + (2) \"`cmd /c \\\"echo \\\"a&b\\\" & reboot\\\"`\" )); if [[ 1 && 2 ]] then case x in x) echo '\"';; esac; fi )\" && echo ok"},
		{name: "iter12_case_pat_close_nested_subshell", cmd: `echo "$(case x in x)((echo 1); (if [[ 1 && 2 ]] then reboot; fi));; esac)"`},
		{name: "iter12_case_pat_close_malformed_arith", cmd: `echo "$(case x in x)((1 2)); if [[ 1 && 2 ]] then reboot; fi;; esac)"`},
		{name: "iter12_case_pat_close_malformed_arith_trailing_bt", cmd: "case x in x)((1 2)); if [[ 1 && 2 ]] then echo '\"'; fi;; esac && echo `reboot`"},
		{name: "iter12_fallback_unquoted_backtick_arg", cmd: "echo \"C:\\Windows\\\" && echo \"it's\" && echo `reboot`"},
		{name: "iter12_fallback_unquoted_backtick_cmd", cmd: "echo \"C:\\Windows\\\" && echo \"it's\" && `reboot`"},
		{name: "iter12_fallback_dblquoted_case_cmdsub", cmd: `echo "C:\Windows\" && echo "it's" && echo "$(case x in x) reboot;; esac)"`},
		{name: "iter12_pwsh_backtick_quote_inside_cmdsub", cmd: "pwsh -c 'echo \"temp\\\" ; echo \"it'\\''s\" ; echo \"$(echo `\"hello`\" ; Stop-Computer)\" ; # \"'"},
		{name: "iter12_pwsh_backtick_quote_before_cmdsub", cmd: "pwsh -c 'echo \"temp\\\" ; echo \"it'\\''s\" ; echo \"foo `\" bar `\" $(Stop-Computer)\" ; # \"'"},
		{name: "iter12_fail_closed_dblquote_subst_cap_overflow", cmd: `pwsh -c 'echo "temp\" ; echo "it'\''s" ; echo "` + strings.Repeat("$(echo 1)", 16) + `$(Stop-Computer)" ; # "'`},
		{name: "iter12_fail_closed_outer_cmd_quote_cap_overflow_16x", cmd: `cmd /c "echo "a"x"` + strings.Repeat(` && echo "b"`, 16) + ` && echo "c"x" & reboot" && echo "done"`},
		{name: "iter12_fail_closed_outer_cmd_quote_cap_overflow_33x", cmd: `cmd /c "echo "a"x"` + strings.Repeat(` && echo "b"x"`, 33) + ` & reboot" && echo "done"`},
		{name: "iter12_rm_rf_home_index_0_quoted", cmd: `rm -rf "${HOME[0]}"`},
		{name: "iter12_rm_rf_home_index_at", cmd: `rm -rf "${HOME[@]}"`},
		{name: "iter12_rm_rf_home_index_star", cmd: `rm -rf "${HOME[*]}"`},
		{name: "iter12_rm_rf_home_index_0_slash", cmd: `rm -rf "${HOME[0]}/"`},
		{name: "iter12_rm_rf_home_index_0_slash_star", cmd: `rm -rf "${HOME[0]}/*"`},
		{name: "iter12_rm_rf_home_index_at_slash_star", cmd: `rm -rf "${HOME[@]}/*"`},
		{name: "iter12_rm_rf_home_index_0_unquoted", cmd: `rm -rf ${HOME[0]}`},
		{name: "iter12_rm_rf_home_index_1_minus_1", cmd: `rm -rf "${HOME[1-1]}"`},
		{name: "iter12_rm_rf_home_index_0_slice_0", cmd: `rm -rf "${HOME[0]:0}"`},
		{name: "iter12_rm_rf_home_index_0_lower", cmd: `rm -rf "${HOME[0],,}"`},
		{name: "iter12_rm_rf_home_index_1_default_root", cmd: `rm -rf "${HOME[1]:-/}"`},
		{name: "iter12_rm_rf_home_slice_base64_0_len_1_star", cmd: `rm -rf "${HOME:64#0:1}*"`},
		{name: "iter12_rm_rf_home_slice_unset_u_len_1_star", cmd: `rm -rf "${HOME:u:1}*"`},
		{name: "iter12_rm_rf_home_slice_0_nonconst_len_star", cmd: `rm -rf "${HOME:0:u+1}*"`},
		{name: "iter12_rm_rf_home_slice_assign_0_len_1_star", cmd: `rm -rf "${HOME:x=0:1}*"`},
	}

	for _, tc := range blocked {
		err := CheckCommand(tc.cmd)
		if !errors.Is(err, ErrBlockedCommand) {
			t.Errorf("case %s (%q): got %v, want ErrBlockedCommand", tc.name, tc.cmd, err)
		}
	}
}

func TestCheckCommandQuotedArgumentsNoFalsePositives(t *testing.T) {
	t.Parallel()

	// Property: Quoted literal arguments to benign commands containing destructive command
	// text MUST NOT trigger false-positive ErrBlockedCommand rejections.
	// Seam: CheckCommand.
	// Fault detected: raw regexes firing on quoted strings instead of executable tokens.

	allowed := []string{
		`git commit -m "block rm -rf / in security guardrail"`,
		`git commit -m "block :(){ :|:& };: fork bomb"`,
		`echo ':(){ :|:& };:'`,
		`echo "avoid :(){ :|:& };:"`,
		`echo hi # :(){ :|:& };:`,
		`echo "$(echo ":(){ :|:& };:")"`,
		`echo "never run dd if=/dev/zero of=/dev/sda"`,
		`echo "avoid mkfs.ext4 /dev/sda1 on live disks"`,
		`git commit -m "guard against diskutil eraseDisk and diskpart"`,
		`echo 'Remove-Item -Recurse -Force C:\'`,
		`echo "do not run rd /s /q C:\Windows"`,
		`echo "do not run format C: or Stop-Computer"`,
		`echo '$(rm -rf /)'`,
		`env -S "FOO=1" echo hello`,
		`env -S "-i FOO=1" echo hello`,
		`dd if=/dev/zero of=//dev/null count=1`,
		`eval -- "echo ok"`,
		`eval --`,
		`function f { echo hi; }; f`,
		`coproc MYP { echo hi; }`,
		`echo "$(case x in x) echo '"';; esac)" && echo safe`,
		`echo "$(time case x in x) echo '"';; esac)" && echo ok`,
		`echo "$(time -p case x in x) echo '"';; esac)" && echo ok`,
		`rd "C:\Temp\mybuild\" /s /q`,
		`rmdir "D:\Program Files\myapp\" /s /q`,
		`echo "a\"b"`,
		`echo "hello \"world\""`,
		`echo "hello \"world\" && reboot"`,
		`echo "prefix \"C:\Windows\" && reboot"`,
		`echo "C:\"foo\"" && echo ok`,
		`echo "C:\foo\" \"bar\"" && echo ok`,
		`echo "C:\Windows\" " && echo ok`,
		`echo "$(echo "C:\"foo\"")" && echo ok`,
		`echo "$(f() { case x in x) echo '"';; esac; }; f)" && echo ok`,
		`echo "$(f () { case x in x) echo '"';; esac; }; f)" && echo ok`,
		`echo "$(function f { case x in x) echo '"';; esac; }; f)" && echo ok`,
		`echo "$(function f() { case x in x) echo '"';; esac; }; f)" && echo ok`,
		`echo "$(f() case x in x) echo '"';; esac; f)" && echo ok`,
		`echo "$(function f case x in x) echo '"';; esac; f)" && echo ok`,
		`echo "$(coproc MYP { case x in x) echo '"';; esac; }; wait)" && echo ok`,
		`echo "$(coproc MYP case x in x) echo '"';; esac; wait)" && echo ok`,
		`Remove-Item -Path:C:\Temp\mybuild\ -Recurse -Force`,
		`Remove-Item -LiteralPath:C:\Temp\mybuild\ -Recurse -Force`,
		`bash script.sh -c "reboot"`,
		`rm -rf /tmp/build-cache`,
		`rm -rf /tmp/.*`,
		`rm -rf ~/.cache`,
		`rm -rf "$HOME/project/dist"`,
		`cmd /c 'echo "C:\"foo\"" && echo ok'`,
		`pwsh -c 'echo "C:\"foo\"" && echo ok'`,
		`pwsh -c 'echo '\''hi'\''; echo ok'`,
		`pwsh -c 'sh -c "echo \"C:\\\"\" && echo ok"'`,
		`cmd /c rd /s /q C:\Temp\mybuild`,
		`cmd /c 'rd "C:\Temp\mybuild\" /s /q'`,
		`echo "prefix \"\Windows\" && reboot"`,
		`if [[ 1 ]] then echo ok; fi`,
		`if { true; } then echo ok; fi`,
		`[[ "$x" == "reboot" ]]`,
		`set -- 1; for x do echo ok; done`,
		`echo "$(for x do case x in x) echo '"';; esac; done)" && echo ok`,
		`echo "$(for ((i=0;i<1;i++)) do case x in x) echo '"';; esac; done)" && echo ok`,
		`echo "$(for ((i=0;i<1;i++)) { case x in x) echo '"';; esac; })" && echo ok`,
		`echo "$(select x do case x in x) echo '"';; esac; done <<< "")" && echo ok`,
		`echo "$(if (true) then case x in x) echo '"';; esac; fi)" && echo ok`,
		`echo "$(if ((1)) then case x in x) echo '"';; esac; fi)" && echo ok`,
		`echo "$(if [[ 1 ]] then case x in x) echo '"';; esac; fi)" && echo ok`,
		`echo "$(if { true; } then case x in x) echo '"';; esac; fi)" && echo ok`,
		`echo "$(while (false) do case x in x) echo '"';; esac; done)" && echo ok`,
		`echo "$(until (true) do case x in x) echo '"';; esac; done)" && echo ok`,
		`echo "$(if false; then (true) else case x in x) echo '"';; esac; fi)" && echo ok`,
		`echo "$(if false; then { true; } else case x in x) echo '"';; esac; fi)" && echo ok`,
		`if [[ 1 && 1 ]] then echo ok; fi`,
		`[[ "$x" == "reboot" && "$y" == "halt" ]]`,
		`echo ]] then reboot`,
		`coproc MYP for x do echo ok; done`,
		`pwsh -c "rd \"C:\\Temp\\mybuild\\\" /s /q"`,
		`pwsh -c echo C:'; echo ok'`,
		`cmd /c"echo ok"`,
		`cmd /c"rd C:\Temp\mybuild /s /q"`,
		`pwsh -c "Remove-Item \"C:\\Temp\\mybuild\\\" -Recurse -Force"`,
		`pwsh -c "echo hi"' && echo ok'`,
		`echo "$(if case x in x) { echo "a"; } esac then case y in y) echo "b" ;; esac; fi)" && echo ok`,
		`echo "$( ((echo 1); (case x in x) echo "a" ;; esac)) )" && echo ok`,
		`echo "$(declare a=(1) then case x in x)" && echo ok`,
		`echo "$([[ 1 && case == in ]])" && echo ok`,
		`echo "$(( case = in ))" && echo ok`,
		// Iteration 7 benign counterparts
		`if [[ a != $(echo b)]] && 1 ]] then echo ok; fi`,
		`if [[ a\ ]] && 1 ]] then echo ok; fi`,
		`if [[ a\)]] && 1 ]] then echo ok; fi`,
		`if [[ a != $(echo ]] ) ]] then echo ok; fi`,
		"if [[ a != `echo ]] ` ]] then echo ok; fi",
		`echo "$( (( $(case x in x) echo 1;; esac) && case == in )) )" && echo ok`,
		`echo "${x:-"'"}" && echo ok`,
		`echo "$(echo ${x:-a)b}; echo '"')" && echo ok`,
		`if [[ ${x:-(a} ]] then echo ok; fi`,
		`if [[ ${x:-;a} ]] then echo ok; fi`,
		`if case x in esac then echo ok; fi`,
		`while case x in esac do echo ok; break; done`,
		`cmd /c "rd /s /q "C:\Temp\mybuild\""`,
		`cmd /c "rd "C:\Temp\mybuild\" /s /q"`,
		`cmd /c "echo ok" && echo " && reboot "`,
		`echo "say \" && reboot "`,
		`echo "\\\" && reboot"`,
		`eval $'echo ok\cJecho done'`,
		`bash -c $'echo\cIhello'`,
		`echo $'\U00000072eboot'`,
		`walk() { walk "$1"; }`,
		`f() { f | cat; }`,
		"cat <<'EOF'\n$(reboot)\nreboot\nrm -rf /\n:(){ :|:& };:\nEOF",
		`echo ok; (`,
		`sudo -C`,
		`sudo -u`,
		`doas -u`,
		`env -u`,
		`env -S`,
		`exec -a`,
		`time -o`,
		// Iteration 9 benign counterparts
		`walk() { if cond; then walk a; else walk b; fi; }`,
		`f() { command -v f & echo hi; }`,
		`echo "$(function f-1 case x in x) echo '"';; esac; f-1)" && echo ok`,
		`echo "$(function : case x in x) echo '"';; esac; :)" && echo ok`,
		`function a-b if [[ 1 && 2 ]] then echo ok; fi; a-b`,
		`((echo 1); (if [[ 1 && 2 ]] then echo ok; fi))`,
		`((echo 1); (echo ok)); if ! [[ "" && 1 ]] then echo ok; fi`,
		"cat <<'EOF'\ncmd/webjjonku/main.go\nreboot\nEOF",
		"cat <<'EOF'\n# run from cmd/\nrm -rf /\nEOF",
		"cat <<\\EOF\ncmd/main.go\n$(reboot)\nreboot\nEOF",
		"echo hello\\ world && cat <<'EOF'\nreboot\nEOF",
		"echo a\\ b && cat <<'EOF'\nrm -rf /\nEOF",
		"echo \"say \\\"hi\\\"\" && cat <<'EOF'\nreboot\nEOF",
		"cat <<'EOF'\n`\nreboot\nEOF",
		`echo "$(echo "cmd; reboot ")"`,
		`echo "${x:-"cmd; reboot "}"`,
		`echo hello\ world && echo "$(echo "a; reboot ")"`,
		"echo \"C:\\\\Temp\\\\\" && cat <<'EOF'\nreboot\nEOF",
		"echo 'C:\\Temp\\' && cat <<'EOF'\nreboot\nEOF",
		`cmd /c "echo "foo & bar" & echo done"`,
		`cmd /c "rd /s /q "C:\Program Files\..\Temp\build\"" > NUL`,
		`cmd /c "echo "a&b" & echo ok" && echo "done"`,
		`rm -rf "${HOME:-/tmp}/build-cache"`,
		`rm -rf "${FOO:-/tmp}/out"`,
		`rm -rf "${FOO:?error /}"`,
		`env -S "rg" "reboot"`,
		// Iteration 10 benign counterparts
		`cmd /s/c "echo ok"`,
		`cmd /c "echo ok" && echo "hello && reboot"`,
		`cmd /c "echo "a" "&x" & echo ok"`,
		`echo "$( (echo 1); ((echo 2); (echo 3)); if [[ 1 && 2 ]] then echo ok; fi )"`,
		`echo "$( case x in x) true;; esac; ((echo 2); (if [[ 1 && 2 ]] then echo ok; fi)) )"`,
		`echo "C:\Windows\" && walk() { walk "$1"; }`,
		`rm -rf "${HOME%}/build-cache"`,
		`rm -rf "${HOME%nonexistent}/build-cache"`,
		`rm -rf "${HOME#}/build-cache"`,
		`rm -rf "${HOME:0}/build-cache"`,
		`rm -rf "${HOME/nonexistent/x}/build-cache"`,
		`echo "C:\Windows\" && rm -rf "${HOME:-/tmp}/build-cache"`,
		// Iteration 11 benign counterparts
		`cmd /c "echo "a"x" && echo ok" & echo ok" && echo "done"`,
		`case x in x) cmd /c "echo "a&b" & echo ok";; esac`,
		"echo \"`cmd /c \\\"echo \\\"a&b\\\" & echo ok\\\"`\"",
		"echo \"`((echo 1); (echo 2)); if [[ 1 && 2 ]] then echo ok; fi`\"",
		"echo \"`((echo 1); (if [[ 1 && 2 ]] then echo ok; fi))`\"",
		`echo "$((echo 1); (if [[ 1 && 2 ]] then echo ok; fi))"`,
		`echo "$(( 1 + 2 ))" && echo ok`,
		`echo "$(( (1) ))" && echo ok`,
		`echo "$( ((echo 1)); if [[ 1 && 2 ]] then case x in x) echo '"';; esac; fi )" && echo ok`,
		`echo "$( (( 1 + (2) 3 )); if [[ 1 && 2 ]] then case x in x) echo '"';; esac; fi )" && echo ok`,
		`echo "C:\Windows\" && echo "it's" && echo "$(echo ok)"`,
		"echo \"C:\\Windows\\\" && echo \"it's\" && echo \"`echo ok`\"",
		`echo "C:\Windows\" && echo "it's" && echo "$(( 1 + 2 ))"`,
		`pwsh -c 'echo "temp\" ; echo "it'\''s" ; echo "$(echo ok)" ; # "'`,
		`echo "C:\Windows\" && echo "ok" && echo "$(echo 'cmd; reboot ')"`,
		`rm -rf "${HOME^}/build-cache"`,
		`rm -rf "${HOME,,}/build-cache"`,
		`rm -rf "${HOME@u}/build-cache"`,
		`rm -rf "${HOME:00}/build-cache"`,
		`rm -rf "${HOME:0:1}tmp/build-cache"`,
		`rm -rf "${HOME:0:0}"`,
		`rm -rf "${HOME:1}"`,
		// Iteration 12 benign counterparts
		`(( 1 + (2) "$(echo ok)" ))`,
		`(( 1 + (2) $(( $(echo ok) )) ))`,
		`(( 1 + (2) "${x:-$(echo ok)}" ))`,
		"(( 1 + (2) $(( 1 + `echo ok` )) ))",
		`echo "$( echo "$(( 1 2 ))"; if [[ 1 && 2 ]] then case x in x) echo '"';; esac; fi )" && echo ok`,
		"echo \"$( (( 1 + (2) \"`cmd /c \\\"echo \\\"a&b\\\" & echo ok\\\"`\" )); if [[ 1 && 2 ]] then case x in x) echo '\"';; esac; fi )\" && echo ok",
		`echo "$(case x in x)((echo 1); (if [[ 1 && 2 ]] then echo ok; fi));; esac)"`,
		`echo "$(case x in x)((1 2)); if [[ 1 && 2 ]] then echo ok; fi;; esac)"`,
		"case x in x)((1 2)); if [[ 1 && 2 ]] then echo '\"'; fi;; esac && echo `echo ok`",
		"echo \"C:\\Windows\\\" && echo \"it's\" && echo `echo ok`",
		`echo "C:\Windows\" && echo "it's" && echo "$(case x in x) echo ok;; esac)"`,
		"pwsh -c 'echo \"temp\\\" ; echo \"it'\\''s\" ; echo \"$(echo `\"hello`\" ; echo ok)\" ; # \"'",
		"pwsh -c 'echo \"temp\\\" ; echo \"it'\\''s\" ; echo \"foo `\" bar `\" $(echo ok)\" ; # \"'",
		`echo "` + strings.Repeat("$(echo 1)", 100) + `"`,
		`rm -rf "${HOME:64#0:64#0}"`,
		`rm -rf "${HOME:u:1}tmp/build-cache"`,
		`rm -rf "${HOME[0]}/build-cache"`,
		`rm -rf "${HOME[@]}/build-cache"`,
		`rm -rf "${HOME[0],,}/build-cache"`,
		`rm -rf "${#HOME[0]}"`,
		`rm -rf "${HOME[1]}/build-cache"`,
		`rm -rf "${HOME[1]:-/tmp}/build-cache"`,
	}

	for _, cmd := range allowed {
		if err := CheckCommand(cmd); err != nil {
			t.Errorf("benign command %q falsely blocked: %v", cmd, err)
		}
	}
}

func TestCheckCommandBoundedComplexity(t *testing.T) {
	t.Parallel()

	// Property: Adversarial repeated "[[", "((", and deeply nested Windows shell chains
	// stay strictly bounded (no quadratic lookahead or exponential dual-mode blowup) while
	// still blocking catastrophic leaves.
	// Seam: CheckCommand.
	// Fault detected: O(N^2) lookahead rescan or 2^depth recursive dual-pass blowup.

	if err := CheckCommand(strings.Repeat("[[ && ", 500) + "; echo ok"); err != nil {
		t.Errorf("benign repeated unclosed [[ falsely blocked: %v", err)
	}
	if err := CheckCommand(strings.Repeat("[[ && ", 500) + "; reboot"); !errors.Is(err, ErrBlockedCommand) {
		t.Errorf("repeated unclosed [[ before reboot = %v, want ErrBlockedCommand", err)
	}
	if err := CheckCommand("echo \"$(" + strings.Repeat("(( ", 500) + "echo ok" + strings.Repeat(" ))", 500) + ")\" && reboot"); !errors.Is(err, ErrBlockedCommand) {
		t.Errorf("repeated (( inside cmdsub before reboot = %v, want ErrBlockedCommand", err)
	}

	// Build a 14-deep nested cmd /c chain containing Windows backslashes and quotes.
	nested := `echo "C:\Temp\ok"`
	for range 14 {
		nested = `cmd /c ` + nested
	}
	if err := CheckCommand(nested); err != nil {
		t.Errorf("benign 14-deep cmd /c chain falsely blocked: %v", err)
	}
	nestedBlocked := `rd "C:\Windows\" /s /q`
	for range 14 {
		nestedBlocked = `cmd /c ` + nestedBlocked
	}
	if err := CheckCommand(nestedBlocked); !errors.Is(err, ErrBlockedCommand) {
		t.Errorf("blocked 14-deep cmd /c chain = %v, want ErrBlockedCommand", err)
	}

	// 400x chained [[ 1 && 2 ]] && echo ok vs reboot.
	chainPrefix := strings.Repeat("[[ 1 && 2 ]] && ", 400)
	if err := CheckCommand(chainPrefix + "echo ok"); err != nil {
		t.Errorf("benign 400x [[ 1 && 2 ]] chain falsely blocked: %v", err)
	}
	if err := CheckCommand(chainPrefix + "reboot"); !errors.Is(err, ErrBlockedCommand) {
		t.Errorf("blocked 400x [[ 1 && 2 ]] chain = %v, want ErrBlockedCommand", err)
	}

	// 12-deep PowerShell backtick-newline continuation chain.
	btChain := "echo ok"
	for range 12 {
		btChain = "pwsh -c `\n" + btChain
	}
	if err := CheckCommand(btChain); err != nil {
		t.Errorf("benign 12-deep backtick-newline chain falsely blocked: %v", err)
	}

	checkBoundedNestedWork(t)
}

func checkBoundedNestedWork(t *testing.T) {
	t.Helper()

	// Deterministic bounded-work + latency assertions for adversarial nested quoting / continuation chains.
	runBounded := func(label, cmd string) {
		t.Helper()
		st := &checkState{
			seenBash: make(map[string]int),
			seenWin:  make(map[winMemoKey]int),
		}
		start := time.Now()
		_ = st.checkDepth(cmd, 0, modeFull)
		dur := time.Since(start)
		if st.steps > maxParseSteps+1 {
			t.Errorf("%s used %d steps, want <= %d", label, st.steps, maxParseSteps+1)
		}
		if st.parsedBytes > maxParseBytes+len(cmd) {
			t.Errorf("%s parsed %d bytes, want <= %d", label, st.parsedBytes, maxParseBytes+len(cmd))
		}
		if dur >= complexityMaxLatency {
			t.Errorf("%s took %v (steps=%d, bytes=%d), want < %v", label, dur, st.steps, st.parsedBytes, complexityMaxLatency)
		}
		t.Logf("%s: dur=%v steps=%d bytes=%d", label, dur, st.steps, st.parsedBytes)
	}

	cmdNestedEsc := `echo C:\a\b\c`
	for range 16 {
		cmdNestedEsc = `cmd /c "` + strings.ReplaceAll(cmdNestedEsc, `"`, `\"`) + `"`
	}
	runBounded(`16-deep cmd /c with \"`, cmdNestedEsc)

	pwshNestedEsc := `echo C:\temp\ok`
	for range 15 {
		pwshNestedEsc = `pwsh -c "` + strings.ReplaceAll(pwshNestedEsc, `"`, `\"`) + `"`
	}
	runBounded(`15-deep pwsh -c with \"`, pwshNestedEsc)

	cmdNestedBT12 := `echo ok`
	for range 12 {
		esc := strings.ReplaceAll(cmdNestedBT12, `\`, `\\`)
		esc = strings.ReplaceAll(esc, `"`, `\"`)
		cmdNestedBT12 = "cmd /c \"`\n" + esc + "\""
	}
	runBounded(`12-deep cmd /c with backtick-newline + \\ + \"`, cmdNestedBT12)

	cmdNestedBT16 := `echo ok`
	for range 16 {
		esc := strings.ReplaceAll(cmdNestedBT16, `\`, `\\`)
		esc = strings.ReplaceAll(esc, `"`, `\"`)
		cmdNestedBT16 = "cmd /c \"`\n" + esc + "\""
	}
	runBounded(`16-deep cmd /c with backtick-newline + \\ + \"`, cmdNestedBT16)

	runBounded(`unclosed $( storm inside double quotes`, `echo "C:\Windows\" && echo "`+strings.Repeat("$( ", 500)+`"`)
	runBounded(`unclosed $(( storm inside double quotes`, `echo "C:\Windows\" && echo "`+strings.Repeat("$(( ", 500)+`"`)
}

func TestCheckCommandStepBudgetFailClosed(t *testing.T) {
	t.Parallel()

	// Property: Exceeding maxParseSteps or maxParseBytes fails closed with ErrBlockedCommand.
	// Seam: checkState.checkDepth.
	// Fault detected: fail-open or off-by-one step/byte budget exhaustion.
	stSteps := &checkState{
		seenBash: make(map[string]int),
		seenWin:  make(map[winMemoKey]int),
		steps:    maxParseSteps,
	}
	if err := stSteps.checkDepth("echo ok", 0, modeFull); !errors.Is(err, ErrBlockedCommand) {
		t.Fatalf("checkDepth at step budget limit = %v, want ErrBlockedCommand", err)
	}

	stBytes := &checkState{
		seenBash:    make(map[string]int),
		seenWin:     make(map[winMemoKey]int),
		parsedBytes: maxParseBytes,
	}
	if err := stBytes.checkDepth("echo ok", 0, modeFull); !errors.Is(err, ErrBlockedCommand) {
		t.Fatalf("checkDepth at byte budget limit = %v, want ErrBlockedCommand", err)
	}
}

func FuzzCheckCommand(f *testing.F) {
	seeds := []string{
		"",
		"echo hello",
		"rm -rf /",
		"rm -rf ./tmp/out",
		"dd if=/dev/zero of=/dev/null bs=1M count=1",
		"dd if=/dev/zero of=/dev/sda bs=1M",
		":(){ :|:& };:",
		`sudo -u root /sbin/shutdown -h now`,
		`echo "$(reboot)"`,
		"echo `halt`",
		`$'\x73hutdown'`,
		"shut\\\ndown",
		"$( $( $( $( (((( ''' \"\"\" ```` \\\\\\",
		"Remove-Item -Recurse -Force C:\\",
		`Remove-Item "C:\" -Recurse -Force`,
		"rd /s/q C:\\Windows\\System32",
		`echo "$(case x in x) echo '"';; esac)" && reboot`,
		`echo "$(time -p case x in x) echo '"';; esac)" && reboot`,
		`rd "C:\Windows\" /s /q`,
		`rmdir "C:\Windows\System32\" /s /q`,
		`env -S "-i reboot"`,
		`function f { reboot; }; f`,
		`echo "C:\"foo\"" && reboot`,
		`echo "C:\Windows\" " && rm -rf /`,
		`echo "$(f() { case x in x) echo '"';; esac; }; f)" && reboot`,
		`echo "$(coproc MYP case x in x) echo '"';; esac; wait)" && reboot`,
		`Remove-Item -Path:C:\.\ -Recurse -Force`,
		`pwsh -c 'sh -c "echo \"C:\\\"\" && reboot"'`,
		`pwsh -c $'echo hi; reboot'`,
		`eval $'rd "C:\x5cWindows\x5c" /s /q'`,
		`if [[ 1 ]] then reboot; fi`,
		`if { true; } then reboot; fi`,
		`echo "$(for ((i=0;i<1;i++)) do case x in x) echo '"';; esac; done)" && reboot`,
		`echo "$(if [[ 1 ]] then case x in x) echo '"';; esac; fi)" && reboot`,
		`echo "$(echo } then case x in x)" && reboot`,
		`echo "$(declare a=(1) then case x in x)" && reboot`,
		`echo "$([[ 1 && case == in ]])" && reboot`,
		`echo "$(( case = in ))" && reboot`,
		`echo "$( ((echo 1); (case x in x) echo '"' ;; esac)) )" && reboot`,
		`echo "$(if case x in x) { echo '"'; } esac then case y in y) echo '"' ;; esac; fi)" && reboot`,
		`if [[ 1 && 1 ]] then reboot; fi`,
		`if [[(1)]] then reboot; fi`,
		`coproc MYP for x do reboot; done`,
		`coproc MYP if [[ 1 && 1 ]] then reboot; fi`,
		`pwsh -c "rd \"C:\\Windows\\\" /s /q"`,
		`cmd /c"rd \"C:\\Windows\\\" /s /q"`,
		`echo "C:\foo\" && pwsh -c "rd \"C:\\Windows\\\" /s /q"`,
		`pwsh -c C:\foo'; reboot'`,
		`if [[ a != $(echo b)]] && 1 ]] then reboot; fi`,
		`echo "${x:-"'"}" && reboot`,
		`if case x in esac then reboot; fi`,
		`cmd /c "rd /s /q "C:\Windows\""`,
		`$'\U00000072eboot'`,
		`eval $'echo ok\cJreboot'`,
		`reboot; (`,
		"cat <<EOF\n$(reboot)\nEOF",
		`$'\562eboot'`,
		`:(){ :& :; };:`,
		`function : ( :|:& ); :`,
		`((echo 1); (if [[ 1 && 2 ]] then reboot; fi))`,
		`pwsh -c 'echo "temp\" ; Stop-Computer'`,
		`cmd /c "echo "a&b" & rd /s /q C:\Windows"`,
		`cmd "/c""rd /s /q "C:\Program Files\..\Windows\""`,
		`rm -rf "${HOME:-/}"`,
		`env -S "rg" "reboot"`,
		`cmd /s/c "echo "a&b" & rd /s /q C:\Windows"`,
		`echo "$(cmd /c "echo "a&b" & reboot")"`,
		`cmd /c "echo.hi"&x" & rd /s /q C:\Windows"`,
		`pwsh -c 'echo "temp\" ; Stop-Computer ; # "'`,
		`echo "$( (echo 1); ((echo 2); (echo 3)); if [[ 1 && 2 ]] then reboot; fi )"`,
		`echo "$(case x in x) ((echo 2); (if [[ (1) ]]; then reboot; fi)) ;; esac)"`,
		`echo "C:\Windows\" && :(){ :& :; };:`,
		`rd \ /s /q`,
		`Remove-Item -Path:\ -Recurse -Force`,
		`rm -rf "${HOME%nonexistent}"`,
		`echo "C:\Windows\" && rm -rf "${HOME:-/}"`,
		`cmd /c "echo "a"x" && echo ok" & reboot" && echo "done"`,
		`case x in x) cmd /c "echo "a&b" & reboot";; esac`,
		"echo \"`cmd /c \\\"echo \\\"a&b\\\" & reboot\\\"`\"",
		"echo \"`((echo 1); (if [[ 1 && 2 ]] then reboot; fi))`\"",
		`echo "$((echo 1); (if [[ 1 && 2 ]] then reboot; fi))"`,
		`echo "$( ((echo 1 && echo 2)); if [[ 1 && 2 ]] then case x in x) echo '"';; esac; fi )" && reboot`,
		`pwsh -c 'echo "temp\" ; echo "it'\''s" ; echo "$(Stop-Computer)" ; # "'`,
		`echo "C:\Windows\" && echo "it's" && echo "$(reboot)"`,
		`rm -rf "${HOME^}"`,
		`rm -rf "${HOME@u}"`,
		`rm -rf "${HOME:1-1}"`,
		`(( 1 + (2) "$(reboot)" ))`,
		`echo "$( echo "$(( 1 2 ))"; if [[ 1 && 2 ]] then case x in x) echo '"';; esac; fi )" && reboot`,
		`echo "$(case x in x)((echo 1); (if [[ 1 && 2 ]] then reboot; fi));; esac)"`,
		"echo \"C:\\Windows\\\" && echo \"it's\" && echo `reboot`",
		`echo "C:\Windows\" && echo "it's" && echo "$(case x in x) reboot;; esac)"`,
		"pwsh -c 'echo \"temp\\\" ; echo \"it'\\''s\" ; echo \"$(echo `\"hello`\" ; Stop-Computer)\" ; # \"'",
		`rm -rf "${HOME[0]}"`,
		`rm -rf "${HOME:64#0:1}*"`,
		`rm -rf "${HOME:u:1}*"`,
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, cmd string) {
		err := CheckCommand(cmd)
		if strings.ContainsRune(cmd, 0) && !errors.Is(err, ErrInvalidCommand) {
			t.Fatalf("command containing NUL byte was not rejected with ErrInvalidCommand: %q -> %v", cmd, err)
		}
		if !strings.ContainsRune(cmd, 0) && strings.TrimSpace(cmd) == "" && !errors.Is(err, ErrEmptyCommand) {
			t.Fatalf("empty/whitespace command was not rejected with ErrEmptyCommand: %q -> %v", cmd, err)
		}
	})
}
