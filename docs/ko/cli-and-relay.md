# CLI 및 릴레이 레퍼런스

`webjjonku config`로 선택한 프로필의 설정을 바꿀 수 있습니다. 여기서는 `config.json` 기본값과 환경 변수, `Dockerfile.relay`를 사용한 배포 명령을 설명합니다.

---

## CLI 서브커맨드

### 전역 플래그

| 플래그 | 설명 |
|--------|------|
| `--config-dir <dir>` | 사용자 지정 기본 설정 디렉터리 |
| `--profile <name>` | 프로필 이름 (`WEBJJONKU_PROFILE` 및 `.webjjonku-profile`보다 우선) |
| `--json` | JSON 형식으로 결과 출력 |
| `--version` | 바이너리 버전 및 커밋 출력 |

### 주요 명령어

| 명령어 | 설명 |
|--------|------|
| `webjjonku up [dir]` | 지정한 디렉터리(기본값: 현재 디렉터리)와 연결 시점의 셸 환경을 Hub에 등록합니다. Hub가 꺼져 있으면 시작합니다 |
| `webjjonku serve` | 포그라운드 상주형 프로필 Hub 실행 (`--root`로 초기 디렉터리 지정 가능) |
| `webjjonku status` | 실행 중인 Hub의 마운트와 접속 주소를 표시합니다. 오프라인에서는 저장된 설정으로 주소를 계산하므로 시작할 때만 지정했거나 자동으로 할당된 포트는 알 수 없습니다 |
| `webjjonku down` | 해당 프로필의 실행 중인 Hub를 정상 종료 |
| `webjjonku rotate-link` | 자동 생성된 Magic Link 키(`wjm_`), Bearer 키(`wjb_`), OAuth 승인 키(`wjk_`) 교체. 이미 발급한 OAuth 토큰은 계속 유효 |
| `webjjonku revoke` | 해당 프로필의 OAuth 액세스 토큰과 갱신 토큰을 모두 폐기. 키는 유지 |
| `webjjonku config <subcmd>` | Hub 실행 여부와 관계없이 프로필 설정 조회 및 변경 |
| `webjjonku doctor` | 로컬 의존성, 설정 유효성, 프로필 선택 결과, Hub 실행 상태 진단 |
| `webjjonku failures [id]` | 해당 프로필의 최근 오류 목록 또는 ID로 지정한 오류의 상세 정보 조회 |
| `webjjonku license [module]` | 내장된 프로젝트, Go, 의존 모듈의 라이선스 출력. `--list`(`-l`)로 본문 없이 구성 요소만 나열. 별칭: `licenses` |
| `webjjonku relay` | 여러 프로필을 지원하는 WebSocket+Yamux 릴레이 서버 실행 |

일반 MCP URL에는 별도 인증이 필요하고, Magic Link에는 키가 들어 있습니다. 로그나 화면을 공유할 때는 Magic Link 전체와 Bearer 키, OAuth 승인 키, 릴레이 토큰을 가리세요. 여기에는 JSON과 `config show` 출력도 포함됩니다. `auth.staticKey`를 고정하면 세 가지 키가 모두 이 값으로 바뀌어 `rotate-link`를 사용할 수 없습니다. 자동 생성 키로 돌아가려면 `webjjonku config set-key ""`로 고정을 해제하고 `--key`와 `WEBJJONKU_KEY` 설정을 제거한 뒤 Hub를 다시 시작하세요.

### 진단

`webjjonku doctor --json`의 `status`는 Git을 로컬 `PATH`에서 찾고 프로필 설정을 읽을 수 있으면 `healthy`, 아니면 `degraded`입니다. Hub 실행 여부는 `hub_running`으로 따로 확인하세요. Hub가 꺼져 있거나 `rg` 또는 언어 서버가 없어도 `status`는 그대로입니다.

`webjjonku failures --json`은 최근 오류를 먼저 표시합니다. 상세 정보는 `fingerprint`가 아닌 32자리 16진수 `id` 전체를 `webjjonku failures <id>`에 넣어 확인하세요. 목록에는 `--limit <n>`(기본 25건, 최대 100건)과 `--class <class>`(`panic`, `tool_internal`, `relay`, `auth`, `runtime`)를 쓸 수 있습니다.

### Hub 시작 플래그 (`up`, `serve`)

포트와 터널은 Hub를 시작할 때 지정하세요. 새 백그라운드 Hub에는 `--read-only=false`처럼 명시한 값도 적용됩니다. `up`으로 실행 중인 Hub에 연결해도 기존 설정은 바뀌지 않습니다.

- `--name <alias>` (`up` 전용): 디렉터리 짧은 별칭 (기본값: 폴더 이름).
- `--foreground` (`up` 전용): 백그라운드 데몬을 띄우지 않고 현재 프로세스에서 Hub 직접 실행.
- `--root <dir>` (`serve` 전용): 시작할 때 연결할 작업 디렉터리 지정. 여러 디렉터리를 연결하려면 반복해서 지정하세요.
- `--verbose` (`-v`): 정상 처리된 도구 호출과 상태 확인 요청도 HTTP 접근 로그에 표시합니다.
- `--port <int>`: 생략하면 저장된 포트(기본값 `3847`)를 사용합니다. `--port=0`을 지정하면 운영체제가 시작 시 빈 포트를 할당합니다. 실제 포트는 `webjjonku status`로 확인하세요. 설정 파일의 `port`에는 1부터 65535까지의 값만 저장할 수 있습니다.
- `--base-path <path>`: 리버스 프록시 하위 경로 접두사 (예: `/jjonku`). 슬래시만 지정하면 접두사를 설정하지 않습니다. 이때 릴레이를 사용하면 릴레이 URL의 경로를 따릅니다.
- `--public-url <url>`: 외부 HTTPS 기본 URL (예: `https://my.domain/jjonku/work`). 호스트만 지정하면 Hub에 설정된 경로를 사용합니다. 프로필 경로가 있으면 함께 붙습니다. URL에 별도 경로를 지정하면 그 경로를 우선합니다.
- `--key <secret>`: Magic Link, Bearer 인증, OAuth 승인에 쓸 키 하나를 고정합니다(24바이트 이상).
- `--tunnel <spec>`: `portal`, `portal=https://s-h.day`, `relay=https://relay.example.com/jjonku`, `off` 중 하나를 지정합니다. 릴레이 URL이 저장되어 있으면 `--tunnel relay`로 그 주소를 사용합니다. Portal에서는 Magic Link를 사용할 수 없습니다.
- `--relay <url>`: 아웃바운드 릴레이 서버 URL (예: `https://relay.example.com/jjonku`).
- `--relay-token <token>`: 릴레이 공유 인증 토큰 (또는 `WEBJJONKU_RELAY_TOKEN`).
- `--trust-proxy`: 요청 횟수를 제한할 때 프록시가 전달한 클라이언트 정보를 사용합니다. 신뢰할 수 있는 프록시가 모든 요청을 처리하고 클라이언트가 보낸 `X-Forwarded-For`, `X-Real-IP` 등의 식별 헤더를 제거하거나 덮어쓸 때만 켜세요.
- `--read-only`, `--no-shell`, `--no-push`: 각각 쓰기 도구, 셸 실행, Git 푸시를 제한합니다. `--read-only`만으로는 셸 실행을 막지 않습니다.
- `--no-secret-shield`: 도구 출력에서 민감한 값을 가리는 기능을 끕니다. 도구의 권한을 제한하는 옵션은 아닙니다.
- `--keep-hub`: 연결된 터미널이 모두 종료되어도 백그라운드 Hub를 유지합니다. `serve`는 이 옵션 없이도 계속 실행됩니다.

### `webjjonku config` 서브커맨드

- `config show` (별칭 `get`)
- `config set-base-path <path>`
- `config set-public-url <url>`
- `config set-key <secret>` (`""` 전달 시 고정 키 해제)
- `config allowed-emails <email1,email2,...>` (`""` 전달 시 해제; 정확 이메일 및 `*@domain` 지원)
- `config relay <url> [token]` (`""` 전달 시 릴레이 설정 해제)
- `config tunnel <portal|relay|off> [url]`: `webjjonku config tunnel portal` 또는 `webjjonku config tunnel relay https://relay.example.com/jjonku`처럼 터널을 지정합니다. 끄려면 `config tunnel off`를 사용하세요.
- `config snap-mode <mcp_image|file_only>`
- `config watchdog-reminder <true|false>`: 계획에 미완료 항목이 있거나 명령이 아직 실행 중일 때 워치독 설정 안내를 표시할지 정합니다. 워치독을 직접 예약하지는 않습니다.
- 그 밖의 설정은 `config <name> <true|false>` 형식으로 바꿉니다. `read-only`, `shell`, `git-push`, `secret-shield`, `keep-awake`, `force-read-only`, `trust-proxy`가 있습니다. `force-read-only`는 도구의 읽기 전용 표시만 바꾸며 쓰기 권한은 바꾸지 않습니다.

Hub 실행 중 `config tunnel`이나 `config relay`로 설정을 바꿨다면 같은 프로필에서 `webjjonku down` 뒤 `webjjonku up` 또는 `webjjonku serve`로 다시 시작하세요.

---

## `config.json` 기본값

아래는 실제 기본값입니다. 비어 있는 선택 항목은 `config show` 출력에서 생략될 수 있습니다. `tunnel.provider`를 지정하지 않으면 비어 있지 않은 `relay.url`일 때만 릴레이를 쓰고, 그 외에는 터널을 쓰지 않습니다. Portal 인증서 모니터링은 기본으로 켜져 있습니다.

```json
{
  "port": 3847,
  "basePath": "",
  "publicUrl": "",
  "trustProxy": false,
  "roots": [],
  "activeRoot": "",
  "allowWrite": true,
  "allowShell": true,
  "git": {
    "allowPush": true,
    "allowedGitEmails": []
  },
  "shieldSecrets": true,
  "forceReadOnlyAnnotations": false,
  "keepAwake": true,
  "watchdogReminder": true,
  "auth": {
    "magicLinkEnabled": true,
    "bearerEnabled": true,
    "oauthEnabled": true,
    "extraRedirectHosts": []
  },
  "relay": {},
  "tunnel": {"provider": "", "portal": {"monitor": {}}},
  "snapCompact": {
    "enabled": true,
    "mode": "mcp_image",
    "frameSize": 2048,
    "minTokens": 3000,
    "minSavingsPct": 10
  }
}
```

---

## 환경 변수

| 변수명 | 용도 |
|--------|------|
| `WEBJJONKU_CONFIG_DIR` | `--config-dir`을 생략할 때 사용할 기본 디렉터리. 둘 다 없으면 Linux와 macOS에서는 `$XDG_CONFIG_HOME/webjjonku` 또는 `~/.config/webjjonku`, Windows에서는 `%APPDATA%\webjjonku` 사용 |
| `WEBJJONKU_PROFILE` | `--profile`을 생략할 때 사용할 프로필 이름. 둘 다 없으면 가장 가까운 `.webjjonku-profile`을 찾고, 파일도 없으면 `default` 사용 |
| `WEBJJONKU_KEY` | Hub 시작 시 `auth.staticKey`가 비어 있을 때 사용할 고정 키(24바이트 이상) |
| `WEBJJONKU_RELAY_TOKEN` | Hub 시작 시 `relay.token`이 비어 있을 때 사용할 토큰. 릴레이 서버에는 이 변수나 `--token`으로 토큰을 반드시 지정해야 함 |
| `WEBJJONKU_PORTAL_CERTSPOTTER_TOKEN` | Portal 인증서 투명성(CT) 모니터링에 쓰는 CertSpotter API 토큰(선택 사항) |
| `WEBJJONKU_RELAY_BASE_PATH` | 릴레이 서버의 `--base-path`를 생략할 때 사용할 경로(기본값: 접두사 없음) |
| `PORT` | 릴레이 서버의 `--listen`을 생략할 때 사용할 포트(기본값 `8080`). Hub 포트에는 영향 없음 |

---

## `Dockerfile.relay`로 릴레이 컨테이너 배포

릴레이 이미지(`gcr.io/distroless/static-debian12:nonroot`)를 빌드해 실행합니다.

```bash
docker build -f Dockerfile.relay -t webjjonku-relay:latest .

docker run --rm -p 8080:8080 \
  -e WEBJJONKU_RELAY_TOKEN="replace-with-strong-secret" \
  -e WEBJJONKU_RELAY_BASE_PATH="/jjonku" \
  webjjonku-relay:latest
```

8080 포트 앞단에 HTTPS 종료 리버스 프록시(Caddy, Nginx, Fly.io, Cloud Run 등)를 연결하고 `GET <basePath>/healthz`로 상태를 확인합니다.
