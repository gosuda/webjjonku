# WebJjonku 시작 가이드

**WebJjonku**(`gosuda.org/webjjonku`)는 로컬 디렉터리를 Gemini Web, ChatGPT Web, HTTP MCP 클라이언트에 연결합니다. 프로필마다 Hub 하나를 실행하며, 각 디렉터리는 연결한 터미널의 셸 환경을 사용합니다.

---

## 사전 요구 사항 및 설치

- **WebJjonku**: [GitHub Releases](https://github.com/gosuda/webjjonku/releases)에서 Linux, macOS, Windows용 압축 파일을 받거나 아래처럼 소스에서 빌드하세요. 그 뒤에는 [`webjjonku update`](cli-and-relay.md#업데이트)로 새 버전을 설치합니다.
- **Go**: 소스 빌드 시 `1.27.5` 이상 (`CGO_ENABLED=0`).
- **선택 도구**:
  - `git`: 저장소 상태, diff, 커밋, 푸시, 워크트리 생성.
  - `rg` (`ripgrep`): 고속 파일 내용 검색 (미설치 시 순수 Go RE2로 자동 폴백).
  - 언어 서버 (`gopls`, `typescript-language-server`, `rust-analyzer`, `pyright-langserver`, `clangd`): 인라인 LSP 진단 및 심볼 탐색.

```bash
# Go 모듈 경로에서 직접 설치
CGO_ENABLED=0 go install gosuda.org/webjjonku/cmd/webjjonku@latest

# 로컬 소스에서 직접 빌드
CGO_ENABLED=0 go build -o webjjonku ./cmd/webjjonku
```

---

## 멀티 어태치 워크플로우 (`webjjonku up`)

MCP 클라이언트에는 Hub 주소를 한 번만 등록하세요. 아래 예시에서는 두 터미널에서 같은 프로필을 사용합니다.

```bash
# 터미널 1
cd ~/projects/backend
webjjonku up

# 터미널 2
cd ~/projects/frontend
webjjonku up
```

두 터미널을 열어 둔 채 세 번째 터미널에서 `webjjonku status`를 실행해 연결된 디렉터리를 확인하세요.

1. 해당 프로필의 Hub가 없으면 첫 번째 터미널에서 `webjjonku _hub`를 백그라운드로 실행합니다. macOS와 Linux에서는 `0600` Unix 소켓으로 `backend`를 연결합니다. Windows에서는 인증된 루프백 TCP를 사용합니다. macOS와 Linux에서도 소켓 경로가 너무 길거나 소켓을 열 수 없으면 루프백 TCP를 사용합니다.
2. 각 터미널에서 `direnv`, `mise` 등 필요한 도구를 먼저 활성화하세요. Hub는 연결 시점의 셸 환경을 디렉터리별로 메모리에 보관합니다. `GH_CONFIG_DIR`, `GIT_CONFIG_GLOBAL`, `AWS_PROFILE` 등은 그대로 전달되며, WebJjonku가 내부용으로 지정한 `WEBJJONKU_*` 변수만 제외됩니다. 도구가 다른 인증 정보를 사용할 수 있으니 주의하세요.
3. 두 번째 터미널은 실행 중인 Hub에 `frontend`를 연결합니다. 이미 실행 중인 Hub의 시작 설정은 바뀌지 않습니다.
4. 두 디렉터리에 같은 Magic Link 또는 `/mcp` 주소로 접근할 수 있습니다. 터미널 1에서 `Ctrl-C`를 누르면 `backend`만 분리되고 `frontend`는 그대로 유지됩니다. 마지막 터미널까지 종료되면 5초 뒤 Hub도 자동으로 정리됩니다(`--keep-hub` 미지정 시). [`webjjonku-gui`](gui.md)로 폴더를 저장한 Hub도 계속 실행되며, 끝내려면 `webjjonku down`을 실행하세요. `up --foreground`로 실행한 Hub는 항상 그 터미널과 함께 끝납니다.

---

## 회사용 / 개인용 계정 분리 (프로필)

프로필마다 URL 경로(`/<profile>/...`), 인증 키, 설정, 메모리, 감사 로그, Git 커밋 이메일 허용 목록을 따로 관리합니다. 아래 표에서 처음으로 일치하는 항목이 프로필을 결정합니다.

| 우선순위 | 지정 방식 | 예시 |
|----------|-----------|------|
| 1 | `--profile` 플래그 | `webjjonku up --profile work` |
| 2 | `WEBJJONKU_PROFILE` 환경 변수 | `export WEBJJONKU_PROFILE=work` |
| 3 | 상위 디렉터리 `.webjjonku-profile` 파일 | `echo work > ~/work/.webjjonku-profile` |
| 4 | 기본값 | `default` |

프로필별로 `git.allowedGitEmails`를 설정해 Hub가 커밋에 허용할 Git 이메일 주소를 지정합니다.

```bash
webjjonku --profile work config allowed-emails "alice@company.com,*@company.com"
webjjonku --profile personal config allowed-emails "alice@gmail.com"
```

---

## Gemini Web / ChatGPT Web 연결

### 방법 A: Magic Link (기본, 로그인 불필요)

1. 리버스 프록시 또는 내장 `webjjonku relay`로 HTTPS 주소를 연결합니다. Portal에서는 Magic Link를 사용할 수 없으므로 OAuth 또는 Bearer 인증을 선택하세요.
2. `webjjonku up`이 출력한 **Magic Link** URL을 복사합니다(예: `https://my.domain/jjonku/work/m/wjm_.../mcp`).
3. Google Gemini Web 또는 ChatGPT Web의 Custom MCP Connector 설정에 붙여넣고 인증 방식을 **No Auth**로 선택합니다.
4. WebJjonku는 키를 `<configDir>/auth.json`(`0600`)에 저장합니다. 키와 호스트, 포트, URL 경로가 그대로면 재시작해도 같은 링크를 쓸 수 있습니다. `--key`, `WEBJJONKU_KEY`, 또는 `webjjonku config set-key`로 고정 키(`24`바이트 이상)를 직접 지정할 수도 있습니다.

### 방법 B: 초경량 OAuth 2.1 (scrypt 없음)

1. 표준 **MCP URL**(`https://my.domain/jjonku/work/mcp`)을 등록하고 인증 방식을 **OAuth**로 선택합니다.
2. 클라이언트가 RFC 9728 / RFC 8414 메타데이터와 동적 클라이언트 등록(`POST /oauth/register`)을 자동으로 진행합니다.
3. 동의 화면에서 `webjjonku up`이 출력한 **OAuth Key**(`wjk_...`)로 승인합니다.

### 방법 C: 고정 Bearer 토큰

커스텀 헤더를 지원하는 HTTP MCP 클라이언트에서는 `/mcp` 엔드포인트에 `Authorization: Bearer wjb_...` 헤더를 전달합니다.

---

## HTTPS 외부 노출 방법

### 기존 리버스 프록시 하위 경로 (Caddy, Nginx, Tailscale Serve)

루트 서브도메인 없이 리버스 프록시 하위 경로만으로 연결할 수 있습니다.

```bash
webjjonku --profile work config set-base-path /jjonku
webjjonku --profile work config set-public-url https://my.domain/jjonku/work
webjjonku up --profile work
```

리버스 프록시에서 `/jjonku/work/*` 경로를 그대로 `http://127.0.0.1:3847`로 전달하면 됩니다. 하위 경로에서 OAuth 2.1을 함께 사용하려면 `/.well-known/oauth-protected-resource/jjonku/work/*`도 같은 업스트림으로 전달하십시오.

### 내장 초경량 릴레이 (`webjjonku relay`)

단일 바이너리 또는 [Dockerfile.relay](../../Dockerfile.relay)로 릴레이 서버를 실행할 수 있습니다.

```bash
# 공개 서버
WEBJJONKU_RELAY_TOKEN="replace-with-strong-secret" \
  webjjonku relay --listen :8080 --base-path /jjonku

# 로컬 개발 머신
WEBJJONKU_RELAY_TOKEN="replace-with-strong-secret" \
  webjjonku up --profile work --relay https://relay.example.com/jjonku
```

릴레이 서버 하나로 `work`, `personal`, `default` 프로필을 함께 운영할 수 있습니다. 프로필마다 WebSocket을 통해 별도의 Yamux 세션을 사용합니다.
