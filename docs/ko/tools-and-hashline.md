# 도구 및 Hashline v2 기술 레퍼런스

이 문서는 **WebJjonku**가 제공하는 32개 네이티브 MCP 도구, 멀티 마운트 별칭 라우팅, Hashline v2 편집 엔진, 아티팩트 스필, 인라인 LSP 진단, 내장 스킬, 그리고 SnapCompact 시각적 압축 도구를 설명합니다.

---

## 와이어 규격 및 멀티 마운트 라우팅

- **도구 구성**: 고정 순서의 32개 네이티브 도구(`snake_case`).
- **어노테이션**: 모든 도구는 `destructiveHint: false`, `openWorldHint: false`를 명시합니다.
- **멀티 마운트 경로 지정**: 하나의 프로필 Hub에 여러 디렉터리가 어태치되어 있을 때:
  - 파일 경로 기반 도구는 `<alias>/<상대경로>` 형식(예: `frontend/src/App.tsx`)으로 다른 마운트의 파일을 바로 지정할 수 있습니다.
  - `exec_command`, `git_status`, `git_log`, `show_diff`, `git_commit`, `git_push`는 선택 파라미터 `workspace`(마운트 별칭 또는 루트 경로)를 지원하며 해당 마운트의 캡처된 쉘 환경으로 실행됩니다.

---

## 전체 도구 목록 (32개)

### 카테고리 A: 워크스페이스 및 환경 (5개)

1. `get_agent_brief`: 5계층 에이전트 브리핑(규율, 환경, 저장된 상태, 스킬, 프로젝트 문서)을 반환합니다.
2. `list_projects`: 어태치된 모든 마운트 별칭, 경로, 활성 표시, 유효 Git 이메일을 나열합니다.
3. `set_project_root`: 허용된 루트 사이에서 활성 워크스페이스를 전환하거나 분리된 Git worktree를 생성합니다.
4. `get_environment`: OS/아키텍처, 활성 `cwd`, 허용 루트, 쉘 정보, 권한 플래그, 활성 exec/LSP 세션을 반환합니다.
5. `get_project_doc`: 최우선 프로젝트 지침 문서(`AGENTS.override.md` -> `AGENTS.md` -> `GEMINI.md` -> `CLAUDE.md`, 최대 `32 KiB`)를 다시 읽습니다.

### 카테고리 B: 파일 작업 및 검색 (8개)

6. `read_file`: 워크스페이스 파일 또는 `artifact://N`을 인라인 범위 선택자(`:N`, `:A-B`, `:A+N`, `:-N`, `:A-B,C-D`, `:raw`), `[PATH#4HEX]` 태그, 100줄 이상 폴딩, 중복 읽기 캐시(`force=true`로 강제 재출력)와 함께 읽습니다.
7. `batch_read`: 최대 16개의 `read`, `grep`, `glob` 요청을 병렬 실행합니다.
8. `write_file`: `*os.Root` 기반 원자적 파일 쓰기, 선택적 `expected_tag` 검증, 인라인 LSP 진단을 수행합니다.
9. `edit`: Hashline v2 패치(`PUT`, `CUT`, `@name` 레지스터, `REM`, `MV`)와 Myers 오래된 태그 복구, 인라인 LSP 진단을 수행합니다.
10. `list_directory`: 디렉터리 항목과 크기/타입을 조회합니다.
11. `tree`: 제한된 깊이의 재귀 디렉터리 트리를 출력합니다.
12. `glob`: `doublestar/v4` 패턴으로 파일을 찾아 최신 수정 시간 순으로 반환합니다.
13. `grep`: `rg --json`(또는 순수 Go RE2 폴백)으로 검색하며 민감 경로 필터링, 접두사 접기, `EditStore` 태그 시딩을 수행합니다.

### 카테고리 C: 언어 서버 프로토콜 (1개)

14. `lsp`: 마운트별 캡처된 쉘 환경으로 LSP 서버를 구동해 `diagnostics`, `definition`, `type_definition`, `implementation`, `references`, `hover`, `symbols`, `rename`, `code_actions`를 제공합니다. 파일 변경은 `*os.Root` 원자적 쓰기와 쓰기 정책 검증을 거칩니다.

### 카테고리 D: 명령 실행 및 쉘 (2개)

15. `exec_command`: 대상 워크스페이스의 캡처된 쉘 환경(`PWD` 동기화, `WEBJJONKU_*` 스크러빙)으로 명령을 실행하며, 긴 작업은 상주 `session_id`로 자동 승격합니다.
16. `write_stdin`: 실행 중인 세션의 출력 폴링, 표준 입력 전송, `\u0003` 인터럽트를 수행합니다.

### 카테고리 E: Git 작업 (5개)

17. `git_status`: 훅을 비활성화한 안전한 `git status --porcelain=v1 -b`.
18. `git_log`: 포맷된 커밋 로그 조회.
19. `show_diff`: 임시 `GIT_INDEX_FILE`을 사용해 저장소 인덱스를 건드리지 않고 체크포인트 또는 `HEAD` 대비 diff를 생성합니다.
20. `git_commit`: 실제 Git 작성자 이메일이 프로필의 `git.allowedGitEmails`와 일치하는지 검증한 뒤 커밋합니다.
21. `git_push`: `git.allowPush` 허용 시 강제 푸시 없이 안전하게 브랜치를 푸시합니다.

### 카테고리 F: 메모리, 계획, 핸드오프 (6개)

22. `recall`, 23. `remember`, 24. `update_memory_note`, 25. `forget_memory_note`: 프로필별 `16 KiB` 예산 내 영구 메모리 노트를 관리합니다.
26. `update_plan`: 실행 계획 체크리스트를 갱신합니다(`in_progress` 항목 최대 1개).
27. `session_handoff`: `.webjjonku/handoffs/<ts>.md`에 6개 섹션 핸드오프 보고서와 선택적 SnapCompact PNG 프레임을 저장합니다.

### 카테고리 G: 스킬 (2개)

28. `skills_list`, 29. `skills_read`: 저장소 스킬, 사용자 스킬, 6개 내장 스킬(`codebase-explore`, `hashline-edit-verify`, `tdd-verify`, `systematic-debug`, `code-review`, `session-handoff`)을 조회합니다.

### 카테고리 H: 미디어, SnapCompact, 시각 (3개)

30. `view_image`: 순수 Go로 이미지를 검사하고 리사이즈해 반환합니다.
31. `pack_to_frames`: 파일, 아티팩트, diff, 핸드오프를 순수 Go SnapCompact(`8on22-bw`) 인덱스 PNG 프레임으로 압축합니다(기본 `mcp_image` 모드는 PNG 저장 + MCP `ImageContent` 반환, `file_only` 모드는 파일 저장만 수행).
32. `clock_curr_time`: 현재 서버 UTC 및 로컬 시각을 반환합니다.

---

## Hashline v2 패치 문법

```text
*** Begin Patch
[main.go#4A12]
PUT 10.=12:
+func Hello() {
+	fmt.Println("hello, webjjonku")
+}
*** End Patch
```

지원 명령: `PUT N.=M:`(구간 교체), `PUT <N:`(앞에 삽입), `PUT >N:`(뒤에 삽입), `PUT >$:`(파일 끝 추가), `CUT N.=M [@name]`(잘라내기/레지스터 저장), `PUT <N @name`(레지스터 붙여넣기), `REM`(파일 삭제), `MV DEST`(이름 변경).
