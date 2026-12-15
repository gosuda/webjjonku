# 아키텍처 및 보안 레퍼런스

각 프로필은 로컬 Hub 하나를 실행합니다. 터미널은 IPC로 디렉터리를 연결합니다. MCP 클라이언트는 Streamable HTTP(`internal/transport`)로 Hub에 직접 요청을 보내거나 릴레이(`internal/relay`)를 거칩니다. Hub는 도구를 실행하기 전에 접근 권한을 확인합니다(`internal/auth`).

---

## 프로필 Hub 및 멀티 어태치 IPC

각 프로필(`default`, `work`, `personal` 등)은 `gofrs/flock`과 원자적 `0600` `instance.lock`(`internal/lock`)으로 최대 1개의 로컬 Hub를 유지합니다.

- **설정 격리**: 명명된 프로필은 `<baseConfigDir>/profiles/<profile>/`(`0700`) 아래에 `config.json`, `auth.json`, `instance.lock`, `hub.sock`, 메모리 노트, 감사 로그를 분리 저장합니다.
- **로컬 IPC (`internal/hub`)**:
  - Unix (`darwin`, `linux`): `0600` Unix 도메인 소켓 `<configDir>/hub.sock` (경로 길이가 OS `sun_path` 제한을 넘거나 소켓을 열 수 없으면 루프백 TCP 사용).
  - Windows: 임시 포트 `127.0.0.1:0` 루프백 TCP.
  - 모든 IPC 요청은 `instance.lock`의 64자리 hex `ipcToken`을 상수 시간 비교로 검증합니다.
- **디렉터리별 셸 환경**: `webjjonku up`은 연결할 때 내부 변수를 제외한 셸 환경을 IPC로 전송합니다. Hub는 이 값을 `workspace.Mount.Env`에 담아 메모리에만 보관하며 JSON에는 포함하지 않습니다. `EnvForPath`는 대상 경로에 맞는 환경을 선택합니다. 연결이 끊기면 `DetachMount`가 저장한 사본을 지웁니다.

---

## 전송 계층 및 3-Way 인증

`internal/transport`는 `github.com/modelcontextprotocol/go-sdk`(`v1.8.0`)로 상태를 저장하지 않는 Streamable HTTP를 제공합니다. TCP나 별도의 `net.Listener`(`StartWithListener` / `ServeListener`)를 사용합니다. JSON-RPC 요청 본문은 `2 MiB`로 제한합니다. `--trust-proxy`를 켰을 때만 `X-Forwarded-For`와 `X-Real-IP`를 클라이언트별 요청 횟수 제한에 사용합니다.

### 1. Magic Link (`/m/<key>/mcp`)

- Gemini Web과 ChatGPT Web의 Custom MCP Connector("No Auth")용 기본 무로그인 경로입니다.
- `0600` `auth.json`에 영구 저장되는 256비트 `wjm_...` 키 또는 사용자가 고정한 `auth.staticKey`(`24`바이트 이상)를 SHA-256 상수 시간 비교(`crypto/subtle`)로 검증합니다.
- `POST` 요청만 허용하며, `GET` 및 잘못된 키 요청은 `Referrer-Policy: no-referrer`, `Cache-Control: no-store` 헤더와 함께 `404 Not Found`를 반환합니다.

### 2. 고정 Bearer 토큰 (`/mcp`)

- `POST <basePath>/mcp` 요청에서 `Authorization: Bearer <wjb_...>`(또는 고정 `staticKey`)를 상수 시간 검증합니다.

### 3. 초경량 OAuth 2.1 (`/mcp`, `/oauth/*`, `/.well-known/*`)

- 인증 코드는 `scrypt`를 사용하지 않고 `golang.org/x/crypto`를 직접 가져오지 않습니다. 암호화에는 Go 표준 라이브러리(`crypto/sha256`, `crypto/rand`, `crypto/subtle`)를 사용합니다.
- RFC 9728(루트 경로 `/.well-known/oauth-protected-resource<basePath>/mcp` 포워딩 포함), RFC 8414, RFC 7591(DCR), RFC 7636(PKCE `S256`), RFC 8707(리소스 바인딩), RFC 7009(`/oauth/revoke`), RFC 9700(리프레시 토큰 패밀리 재사용 탐지 및 전체 폐기)을 구현합니다.
- 리다이렉트 허용 목록에 Google Gemini Web(`oauth-redirect*.googleusercontent.com`, `vertexaisearch.cloud.google.com`), ChatGPT Web(`chatgpt.com`, `chat.openai.com`), 루프백 HTTP, `auth.extraRedirectHosts`를 포함합니다.

---

## 초경량 릴레이 (`internal/relay`)

`webjjonku relay`는 HTTP 요청을 Yamux로 전달합니다. 연결된 프로필의 세션은 메모리에만 보관합니다.

- 로컬 Hub는 `Authorization: Bearer <relayToken>`으로 `GET <basePath>/_relay/connect?profile=<name>`에 접속합니다.
- 프로필마다 `gorilla/websocket` 바이너리 프레임 위의 `hashicorp/yamux` 세션을 유지하며(15초 keepalive, `1s..15s` 지수 백오프 재연결), Hub의 `transport.Server.ServeListener(session)`으로 직접 HTTP 요청을 전달합니다.
- 오프라인 프로필 요청에는 `503 Service Unavailable`(`hub_offline`)과 `Retry-After: 5`를 반환합니다.
- `relay.SanitizePath`는 릴레이 로그에 기록하는 경로에서 `/m/<secret>/`를 `/m/[REDACTED]/`로 바꿉니다.

---

## 도구 미들웨어 파이프라인 및 보안 경계

1. **커널 `*os.Root` 격리**: 파일 읽기, 원자적 쓰기, Hashline 편집, LSP `rename`/`code_actions` 편집은 `*os.Root`와 16-hop 심볼릭 링크 검증 및 쓰기 정책 검사기를 통과합니다.
2. **OS 민감 경로 차단**: `.ssh`, `.gnupg`, `.aws`, `.kube`, `.docker`, `.npmrc`, `.netrc`, `.git-credentials`, 키체인, 브라우저 자격 증명, `/etc/shadow`, `/etc/sudoers`, WebJjonku 설정 디렉터리를 직접 읽기와 `grep`(`rg` 및 Go RE2) 모두에서 차단합니다.
3. **`--no-shell` Git 보호**: `allowShell=false`일 때 `.git` 자체와 `.git/hooks/*`, `.git/config`, `.gitmodules` 쓰기를 차단합니다.
4. **Git 이메일 가드레일**: `git_commit`은 유효한 커밋 작성자 이메일을 확인해 프로필의 `git.allowedGitEmails`(정확 일치 또는 `*@domain` 와일드카드)에 없으면 거부합니다.
5. **Secret Shield 및 환경 변수 스크러빙**: RE2 비밀 패턴, 끝 마커가 잘린 PEM 개인키, `wjm_`/`wjb_`/`wjk_`/`wja_`/`wjr_`/`wjsec_` 토큰, 동적 등록된 사용자 `staticKey`를 마스킹하며, 자식 프로세스 실행 전 `WEBJJONKU_KEY`, `WEBJJONKU_RELAY_TOKEN`, `WEBJJONKU_IPC_TOKEN`, `WEBJJONKU_OAUTH_*` 등 내부 환경 변수를 제거합니다.
