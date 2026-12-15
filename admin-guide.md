# usersync 운영 가이드 (admin-guide)

> 파일 서버의 SMB 사용자/그룹을 **선언 파일(`roster.yaml`) 편집 → `usersync apply`** 로 관리하는 실무 절차.
> 설계 배경·근거는 [`plan.md`](./plan.md), 사용 요약은 [`README.md`](./README.md).

---

## 0. 정신 모델 (딱 이것만 기억)

- **`roster.yaml`이 유일한 진실.** 시스템을 손으로 만지지 말고 **선언만 편집**한다.
- 반복 리듬: **편집 → `usersync plan`(미리보기, 무변경) → `usersync apply`(수렴).**
- `apply`는 **절대 삭제하지 않는다**(비활성까지만). 완전 삭제는 `usersync purge`만.
- **UID/GID < 1000 및 예약 대역은 불가침** — 설정으로도 못 건드린다.
- 모든 변경은 Git 커밋으로 남긴다 → 계정 관리 이력 = git 이력.
- roster 를 **나눠 쓰면**(§3.8) 원본은 `roster.base.yaml` + `rosters/<그룹>` 이고 `roster.yaml` 은 `usersync render` 의 생성물이다. 서버(파드)는 여전히 `roster.yaml` 하나만 읽는다.

접근 모델: 연구원은 **SMB로 자기 홈만** 쓰고 **SSH/콘솔 로그인은 불가**(nologin 셸 + 유닉스 비번 잠금). SMB 비번만 별도(tdbsam).

---

## 1. 최초 셋업 (한 번만)

### 1.1 바이너리 배치
정적 단일 바이너리다. 셋 중 하나로 배치한다.

```sh
go install github.com/lesomnus/usersync@latest       # 1) Go 툴체인이 있으면
CGO_ENABLED=0 go build -o usersync .                # 2) 소스에서 직접
```

3) 컨테이너 이미지에서 **꺼내** 쓴다. `ghcr.io/lesomnus/usersync`는 실행 환경이 아니라
   **바이너리 운반체다** — `FROM scratch`라 `getent`/`useradd`/`smbpasswd`/`testparm`이 없고,
   이들 없이는 `apply`·`plan`·`export`·`audit`이 전부 실패한다. 이미지를 직접 돌리지 말고 이렇게 쓴다:

```dockerfile
COPY --from=ghcr.io/lesomnus/usersync:edge /usersync /usr/local/bin/usersync
```

usersync를 실제로 돌리는 곳(호스트든 컨테이너든)에는 **shadow-utils(또는 busybox/pw)와
samba-common-bin이 이미 있어야 하고 root여야 한다.** 계정을 만드는 것은 usersync가 아니라
그 도구들이고, usersync는 선언에 맞게 그것들을 호출할 뿐이다.

roster에 `readers`를 쓴다면 여기에 두 가지가 더 필요하다 — **`mount`(util-linux 2.39+,
`X-mount.idmap` 지원)와 `CAP_SYS_ADMIN`**(컨테이너면 `privileged: true`). 읽기 전용 그룹은
파일에 쓰는 권한이 아니라 **마운트**이기 때문이다(§3.2b). 없으면 `apply`가 그 액션에서
실패하고, reader는 접근을 얻지 못한다 — 조용히 넓어지는 쪽이 아니라 막히는 쪽으로 틀린다.

### 1.2 시드 생성 (초기 비번 파생용)
초기 SMB 비번은 시드에서 **결정적으로 파생**된다. 시드는 roster에 넣지 않고 별도 파일/환경변수로 준다.
```sh
umask 077
openssl rand -base64 32 > seed.secret   # mode 0600
```
- `seed.secret`은 **절대 커밋 금지**(이미 `.gitignore`에 있음). 안전하게 백업해 둔다 — 잃어버리면 기존 초기 비번을 재계산할 수 없다.
- 또는 `USERSYNC_SEED` 환경변수로 주입 가능.

### 1.3 운영 설정 `usersync.yaml`
경로·관리 범위·보호 범위·provider를 정의한다. 기본값은 아래 배치를 가정한다:
```yaml
paths:
  home: /research/home
  groups: /research/groups
manage:
  uid: { min: 3000, max: 9999 }   # 사용자(UPG gid=uid 동일 범위)
  gid: { min: 10000, max: 19999 }   # 팀 그룹
protect:
  system_floor: 1000              # 이 값 미만은 불가침(코드가 최소 1000 보장)
mode: manage                      # manage | audit — audit은 AD 인계 후(§3.7)
on_out_of_scope: error            # error | skip
seed_file: ./seed.secret
provider: auto                    # auto | shadow-utils | busybox | pw
overlay: roster.live.json         # (선택) live overlay 경로 — §4.4. 없으면 roster.yaml만
```
스키마 상세는 [plan.md §4](./plan.md).

### 1.4 기존 상태 흡수 (부트스트랩)
파일 서버엔 이미 수동 계정이 있다. 백지에서 시작하지 말고 현재 상태를 `roster.yaml`로 뽑아낸다:
```sh
sudo ./usersync export > roster.yaml      # 관리 범위(3000+/10000+) 안의 실제 계정을 역출력
$EDITOR roster.yaml                        # 검토·정리
git add roster.yaml usersync.yaml && git commit -m "adopt usersync"
sudo ./usersync plan                       # action 0건이어야 정상(= 흡수 정합성 확인)
```
> plan.md §1 기준, 관리 범위 밖(3000 미만)의 테스트 계정(alice/bob 등)은 export에 **안 나온다**. 필요하면 수동 정리: `sudo smbpasswd -x alice; sudo userdel alice; sudo groupdel team-a` 등.

---

## 2. `roster.yaml` 형식 (요약)

```yaml
groups:
  - { name: team-a, gid: 10001, description: Perception team }
users:
  - name: skim
    uid: 3001
    full_name: Sunghyun Kim        # 표시용 실명(GECOS). 콤마·콜론 불가.
    groups: [team-a]               # 보조 그룹. 생략=홈만.
  - name: park
    uid: 3004
    status: disabled               # SMB off, 홈·계정·uid 유지 (휴직)
  - name: oldhand
    uid: 3005
    status: reserved               # 계정 없음, uid만 예약(재사용 차단)
```
- **1차 그룹은 UPG**: 툴이 사용자명과 같은 개인 그룹을 gid=uid로 만든다.
- uid/name은 **active/disabled/reserved 전체에 걸쳐 유일**해야 한다(= 재사용 방지).
- **이름 규칙**: user/group name은 `^[a-z_][a-z0-9_-]{0,31}$`(소문자/숫자/`_`/`-`, 선행 대시·공백·대문자·`/` 불가). `global`/`homes`/`printers`는 Samba 예약 섹션명이라 그룹명으로 못 쓴다. `full_name`·`description`에 개행/콤마/콜론 불가.

---

## 3. 자주 하는 일 (Task 별)

> 모든 변경은 **plan으로 먼저 확인**하고 apply. `apply`/`purge`는 root 필요.

### 3.1 신규 연구원 온보딩
```yaml
# roster.yaml users: 에 추가
  - name: skim
    uid: 3001                      # 3000–9999 중 비어있는 값
    full_name: Sunghyun Kim
    groups: [team-a]
```
```sh
sudo ./usersync plan --commands    # 나갈 명령(useradd/usermod/smbpasswd …) 검토
sudo ./usersync apply              # 생성: UPG→useradd→홈(0700)→보조그룹→비번잠금→SMB등록·활성
./usersync passwd --seed-file seed.secret skim   # 초기 SMB 비번을 확인해 사용자에게 전달
```
- 사용자는 SMB로 `\\<서버>\skim`(자기 홈) 접속. 서버 로그인은 불가.

### 3.2 팀 신설 / 팀 배정 변경
```yaml
groups:
  - { name: team-b, gid: 10002, description: Planning team }
users:
  - name: jlee
    uid: 3002
    groups: [team-a, team-b]       # 소속을 '정확한 집합'으로 선언
```
```sh
sudo ./usersync apply              # 그룹 생성+폴더(2770 setgid), 보조그룹 치환
sudo ./usersync shares --write --reload   # (선택) smb.conf에 [team-b] 공유 자동 추가
```
> `users[].groups`는 **치환**이다(추가 아님). roster에 적힌 집합이 곧 그 사용자의 전체 보조그룹.

### 3.2b 읽기 전용 그룹 (`readers`)
다른 팀에게 **읽기만** 열고 싶을 때. 짝이 되는 그룹을 하나 만들고 `readers`에 적는다.
```yaml
groups:
  - { name: team-a, gid: 10001, readers: [team-a-ro] }
  - { name: team-a-ro, gid: 10011 }      # 평범한 그룹. 사람은 users[].groups로 넣는다
```
```sh
sudo ./usersync apply
./usersync explain team-a               # 누가 읽을 수 있고, 뷰가 실제로 떠 있는지
```

권한은 **파일에 쓰이지 않는다.** reader 그룹의 자기 폴더 안에 팀 폴더를 읽기 전용·idmapped
로 bind 한다:
```
디스크   <groups>/team-a              root:team-a  2770 / 0660   ← 그대로
뷰       <groups>/team-a-ro/team-a    ro, team-a 의 gid 가 team-a-ro 로 보인다
```
그래서 reader 는 평범한 그룹 모드 비트로 읽고, 쓰기는 커널이 `EROFS` 로 막는다. 판정이
커널이므로 **웹과 SMB 가 따로 설정 없이 일치**하고, `smb.conf` 는 한 줄도 안 바뀐다 —
reader 그룹의 기존 공유가 그 뷰를 이미 서빙한다.

알아둘 것:
- reader 는 팀 그룹 **구성원이 아니다.** 팀 폴더 직접 경로는 계속 막혀 있고, 뷰가 없으면
  그냥 못 읽는다(실수해도 넓어지지 않는다).
- 마운트는 **마운트 네임스페이스 소속**이라 데이터를 서빙하는 컨테이너마다 각자 만든다.
  그래서 `apply --nss-only` 도 이 액션만은 건너뛰지 않는다.
- **재부팅하면 사라지고, 사라져도 된다.** `apply` 가 상수 시간에 다시 만든다.
- reader 그룹이 **소유한** 파일은 그 뷰에서 안 보인다(매핑의 도착지는 출발지가 될 수 없다).
  reader 그룹으로 `chgrp` 하지 않으면 된다.

### 3.2c 하위 폴더 빌려주기 (`shares`)
팀 A 의 하위 폴더 하나를 팀 B 가 **한동안 같이 읽고 써야** 할 때. 폴더를 옮기지 않고, 주는 팀에 선언한다(usersync#35).
```yaml
groups:
  - name: team-a
    gid: 10001
    shares:
      - path: proj          # <groups>/team-a/proj   (A 폴더 기준 상대 경로)
        to: team-b          # 받는 팀 — 선언된 그룹, 자기 자신 불가
        at: collab/proj     # <groups>/team-b/collab/proj   (B 폴더 기준 상대 경로)
        until: 2027-03-31   # 선택. 이 날짜까지(포함), 서버 타임존 기준
        create: true        # 선택. <groups>/team-a/proj 가 없으면 만든다
  - { name: team-b, gid: 10002 }
```
```sh
sudo ./usersync plan                # + mount-share team-b/collab/proj (lent by team-a: proj until 2027-03-31)
sudo ./usersync apply
./usersync explain team-a           # lends … mounted / NOT MOUNTED
```

reader 뷰와 같은 idmapped bind 에서 `ro` 만 빠지고, 원본이 하위 폴더로 좁아진 것이다:
```
원본     <groups>/team-a/proj            디스크 그대로
마운트   <groups>/team-b/collab/proj     rw, team-a 의 gid 가 team-b 로 보인다 (나머지 id 는 그대로)
```
B 멤버는 그룹 모드 비트로 읽고 쓰고, B 가 만든 파일은 **디스크에 team-a 의 gid 로** 기록된다(매핑을 거꾸로 탄다). 공유된 트리의 파일은 chown/chmod/walk 하지 않는다 — 선언·유지·만료 모두 마운트 한 번.

알아둘 것:
- `at` 이 없으면 만든다(`2770 root:team-b`, 중간 디렉터리도). 이미 있는데 **비어 있지 않으면 마운트하지 않는다**(B 의 파일을 가리게 되므로) — `share-blocked` 알림으로 남기고 나머지는 계속한다. `path` 가 없을 때, 경로 중간에 심볼릭 링크가 있을 때도 같다.
- **`create: true`**(기본 false, usersync#39): `path` 가 없으면 막지 않고 **만든다**. 중간 디렉터리도 A 폴더 안이면 같이 만든다. 소유와 모드는 A 의 팀 폴더와 같다 — `root:team-a`, 그 그룹 폴더의 모드(`2770`, `anonymous` 면 `2775`/`2777`), setgid 포함. 그다음 평소처럼 마운트한다. `plan` 에는 `mount-share` 앞에 `+ create-share-source team-a/proj gid=10001 (… make it root:team-a 2770 …)` 로 나온다. **이미 있는 폴더는 건드리지 않는다**(chown·chmod 없음, walk 없음). 경로의 심볼릭 링크는 여전히 거부한다. 두 파드 모두 만들 수 있고(`--nss-only` 도), 먼저 만들어진 것은 그대로 쓴다. A 의 팀 폴더 자체는 이 방식으로 만들지 않는다(그건 그룹 폴더다).
- **막힌 공유는 다시 시도한다**: 막힌 공유(`create` 없이 `path` 가 없음, `at` 이 비어 있지 않음, 링크 등)가 하나라도 남으면 `watch` 는 파일 변경과 별도로 **1분마다** cycle 을 다시 돈다. 막힌 것이 없어지면 멈춘다. 손으로 폴더를 만들거나 파일을 옮기면 재시작 없이 붙는다. 어떤 cycle 이든 끝난 뒤 1분이 지나야 다음 재시도가 오므로 더 자주 돌지는 않는다.
- `until` 이 지나거나 roster 에서 지우면 **lazy umount**(`umount -l`). 새 접근은 즉시 막히고 이미 열린 파일만 닫힐 때까지 동작한다. 마운트 지점(빈 디렉터리)은 남긴다. `watch` 는 가장 가까운 `until` 시각에 맞춰 한 번 더 돈다(`--interval` 이내).
- 마운트는 네임스페이스 소속이라 SMB 파드와 웹 파드(`--nss-only`)가 **각자** 만든다. 재시작으로 사라져도 다음 cycle 이 다시 만들고, 그 사이에 roster 에서 빠진 공유는 다음 cycle 에 찾아서 내린다.
- 검증(위반 시 roster 거부): `path`·`at` 은 비어 있지 않은 깨끗한 상대 경로(`.`·`..`·`.trash` 구성 요소 금지), `to` 는 선언된 다른 그룹이고 `anonymous` 가 아니어야 한다(세상에 열린 폴더 안에 붙으면 빌려준 폴더도 열린다). `at` 의 첫 구성 요소가 그룹 이름이면 거부(옛 reader 뷰 자리). 같은 팀의 `path` 끼리, 같은 받는 팀의 `at` 끼리, 한 팀이 빌려주는 `path` 와 받는 `at` 끼리 **포함 관계 금지**(같은 경로 포함). `all` 그룹은 받을 수 있고, `anonymous` 팀도 빌려줄 수 있다.
- 받는 팀에 reader 가 있으면: 커널은 idmapped 마운트가 들어 있는 트리를 다시 idmap 하지 않는다(EPERM). 그래서 B 의 뷰를 새로 마운트해야 하는 cycle 에서는 B 가 받은 공유를 잠깐 내렸다가 뷰를 만든 뒤 다시 올린다. B 의 reader 에게는 공유가 보이지 않는다(B 에게 빌려준 것이지 B 의 reader 에게 준 것이 아니다).
- `shares` 는 **git 으로만** 바꾼다. overlay 는 이 키를 거부한다.

### 3.3 오프보딩 (퇴사·휴직) — 데이터 보존, UID 예약
**항목을 지우지 말고 `status`만 바꾼다.** 지우면 uid 예약이 풀려 나중에 재사용→파일 오소유 사고가 난다.
```yaml
  - name: park
    uid: 3004
    status: disabled               # 휴직: SMB만 차단, 홈·계정 유지
```
```sh
sudo ./usersync apply              # smbpasswd -d 만. 홈 데이터 그대로.
```
- **복귀**: `status`를 지우면(=active) `apply` 시 SMB 재활성(비번·데이터 그대로).
- **영구 은퇴**(계정도 없애되 번호는 영구 예약): `status: reserved`.

### 3.4 비밀번호 전달 / 재설정
usersync는 **기존 비번을 자동 재설정하지 않는다**(사용자가 바꾼 비번 보존).
```sh
# 초기 비번 확인(온보딩 전달용, 또는 분실 시 되돌릴 값)
./usersync passwd --seed-file seed.secret skim

# 강제로 초기 비번으로 되돌리기 / 임의 재설정
sudo smbpasswd -a skim             # 대화형으로 새 비번 입력
```
> 플래그는 인자 앞: `usersync passwd --seed-file s skim` (§6 참고).

### 3.5 완전 삭제 (위험)
정말 계정·홈까지 없앨 때만. 홈은 먼저 아카이브된다.
```sh
sudo ./usersync purge --yes skim   # 홈 tar 백업 → smbpasswd -x → 계정+UPG 해제 → 홈 삭제
```
- purge는 uid 재사용 방지용 `status: reserved` **스니펫을 출력**한다 → roster에 붙여넣고 커밋(주석 보존). `--reserve`를 주면 roster 파일에 직접 기록하지만 주석/서식이 사라진다.
- 홈 아카이브가 실패하면 **삭제를 중단**한다(데이터 손실 방지). GECOS에 콜론이 있어도 홈 경로를 정확히 파싱한다.

### 3.6 정기 드리프트 점검
```sh
sudo ./usersync plan                       # 무변경이어야 정상. 뭔가 나오면 누가 손댄 것.
sudo ./usersync export | diff - roster.yaml   # 실제↔선언 델타
./usersync audit                           # roster의 번호 ↔ 실제 해석 결과 (root 불필요)
```
cron/CI로 주기 실행하면 좋다. `--json`으로 기계가독 출력.

`audit`은 `plan`과 다른 것을 본다. `plan`은 "무엇을 바꿔야 하는가"를, `audit`은 **"이름이 선언한 번호로 해석되는가"**를 묻는다. 후자는 계정을 남이 관리할 때(§3.7) 유일하게 남는 검사이고, 대역 안의 미선언 계정이나 두 이름이 한 번호를 공유하는 상황처럼 **roster 자체 검증으로는 볼 수 없는 것**을 잡는다.

### 3.7 AD로 인계 (온프렘 AD 도입 시)

전체 계획·근거·`smb.conf` 변경은 [`identity-roadmap.md`](./identity-roadmap.md)에 있다. 명령만 요약하면:

```sh
# 1) 지금 쓰는 번호를 AD에 심을 형태로 뽑는다 (uid를 바꾸면 안 되는 이유는 로드맵 §3)
./usersync export --format csv > ids.csv

# 2) 도메인 조인 후, nsswitch가 files→winbind 순이면 기존 동작은 그대로다.
#    한 명씩 로컬 계정만 놓아준다. 홈은 그대로 남는다.
sudo ./usersync detach --keep-upg skim

# 3) 전원 인계가 끝나면 usersync.yaml에 mode: audit 을 넣고, 이후로는 감시만 한다.
./usersync audit
```

- `detach`는 **roster가 그 사용자를 계속 선언할 때만** 실행된다. 그 항목이 uid 예약이자 복구 경로다 — 잘못되면 `usersync apply` 한 번으로 로컬 계정이 되살아난다.
- `detach` 직후 이름을 다시 조회해 **다른 uid로 해석되면 에러로 중단**한다. 이름과 파일이 분리된 상태이므로 즉시 되돌려야 한다.
- `--keep-upg`는 사용자의 개인 그룹(UPG)을 `/etc/group`에 남긴다. 남기지 않으면 AD에 대응 그룹 객체가 없어
  `ls -l`이 그룹을 숫자로 표시한다([identity-roadmap.md](./identity-roadmap.md) §7 Step 5).
- `mode: audit`에서는 `apply`/`purge`가 거부된다. `detach`와 `shares`는 계속 쓸 수 있다.

### 3.8 roster 나누기 — 팀별 멤버 파일 (`roster.base.yaml` + `rosters/`, `usersync render`)

`roster.yaml` 이 파일 하나면 어느 팀의 멤버를 고치든 계정·uid 원장을 고치든 같은 파일, 같은 리뷰 조건이다. 팀 멤버십은 그 팀이, 원장과 권한성 설정은 관리자가 고치게 하려면(파일별 CODEOWNERS) 그룹마다 파일이 따로 있어야 한다(usersync#42).

```
roster.base.yaml   중앙 원본 — 계정·uid, 프로필, 그룹과 gid, owners·readers·shares·description, 권한성 필드
rosters/<그룹>     그 그룹의 멤버. 한 줄에 한 명
roster.yaml        생성물 = usersync render --base roster.base.yaml --members rosters
```

```yaml
# roster.base.yaml
groups:
  - { name: rl,        gid: 10014, readers: [rl-reader] }   # members 는 rosters/rl
  - { name: rl-reader, gid: 10033 }                         # members 는 rosters/rl-reader
  - { name: dev-resources, gid: 10025, all: default }       # all 그룹 — 파일 없음
```
```
# rosters/rl
aswin.nahrendra
donghu.kim
# 2026-12 협업으로 추가
kiyoung.song
```

**파드는 바뀌지 않는다.** 합치는 것은 CI 에서 돌리는 `render` 이고, 결과는 새 키가 없는 평범한 `roster.yaml` 이다. 그래서 `apply`·`watch`·`roster`·live overlay·darak 이 그대로이고 옛 usersync 도 그대로 읽는다. `roster.base.yaml` 도 평범한 roster 다(멤버를 옮긴 그룹이 `members` 없이 선언돼 있을 뿐).

규칙(어기면 파일 이름·줄 번호와 함께 거부, 한 번에 전부 보고):
- **파일 이름 = 그룹 이름.** 확장자 없이 `rosters/<그룹>`, 그 그룹이 base 에 선언돼 있어야 한다. `rosters/` 에는 멤버 파일만 둔다 — 다른 파일(README 등)·하위 디렉터리·심볼릭 링크는 오류. 디렉터리가 없어도 오류다(경로 오타로 옮긴 팀의 멤버가 몽땅 비는 것을 막는다).
- **한 줄에 한 명.** 앞뒤 공백은 무시, 빈 줄과 `#` 로 시작하는 줄은 무시. 이름 뒤에 주석을 붙일 수는 없다(`alice # 팀장` 은 잘못된 이름). 이름은 유효해야 하고, base 에 선언된 사용자여야 하고, 한 파일 안에서 한 번만.
- **멤버는 한 곳에서만.** 멤버 파일이 있는 그룹이 base 에도 `members` 를 적으면(`[]` 포함) 오류. `all` 그룹의 멤버 파일도 오류. 파일이 없는 그룹은 지금처럼 base 의 `members` 를 쓰므로 **그룹별로 차례로 옮길 수 있다.** 파일이 하나도 없으면 결과 = base + 머리말.
- 멤버 파일로는 멤버만 정할 수 있다(형식에 다른 것을 적을 자리가 없다). 다만 남의 데이터에 접근하는 그룹(`read_all`, 다른 팀이 `readers`·`shares` 로 지목한 그룹)의 멤버 파일은 관리자 소유로 둔다 — 배포 레포의 CODEOWNERS 몫.

출력:
- 맨 위에 "생성된 파일 — base 와 `rosters/` 를 고칠 것" 머리말, 그 아래는 **base 를 바이트 그대로**(주석·빈 줄·`{ … }` 안의 정렬 공백까지) 두고, 멤버 파일이 있는 그룹에만 `members` 를 넣는다. 순서는 파일에 적힌 순서.
- `members` 표기는 그 그룹 항목의 모양을 따른다: 한 줄짜리 `{ … }` 그룹은 닫는 괄호 앞에 `members: [a, b]` 를 넣어 한 줄을 유지하고, 블록 그룹은 한 줄에 한 명인 블록 목록을 넣는다(긴 팀도 멤버 하나 바뀌면 `roster.yaml` diff 가 한 줄).
- 같은 입력이면 항상 같은 바이트다. 머리말은 경로의 마지막 이름만 쓰므로 `rosters`·`./rosters/`·절대 경로 어느 것으로 줘도 같다.
- 결과는 `validate` 와 같은 검사(설정의 id 범위·`on_out_of_scope`·`paths.views` 포함)를 통과해야 출력된다. live overlay 는 읽지 않는다(그건 서버에서 `roster.yaml` 위에 얹는 것).

```sh
./usersync render --base roster.base.yaml --members rosters > roster.yaml   # 합치기 (플래그 기본값이 이 경로다)
./usersync render --check roster.yaml     # PR CI: 다르면 diff(stdout)와 이유(stderr)를 내고 0 이 아닌 값으로 끝남
```
- **PR CI(필수 검사)**: `render --check roster.yaml`. 규칙 위반·검증 실패도 실패. `roster.yaml` 을 직접 고친 PR 은 거부한다.
- **`main` push 워크플로**: `roster.base.yaml`·`rosters/**` 가 바뀌면 렌더해서 `roster.yaml` 을 커밋한다.
- **되돌리기**: 워크플로를 끄고 `roster.yaml` 을 다시 원본으로 직접 고친다.

`usersync member` 는 roster 를 그 자리에서 고치는데, 생성물을 고치면 다음 렌더에서 덮어써진다. 나눠 쓸 때는 `--members` 를 준다:
```sh
./usersync member add --roster roster.base.yaml --members rosters bob team-x   # base 에 멤버가 있는 그룹: base 를 고친다
./usersync member add --roster roster.base.yaml --members rosters bob rl       # 멤버 파일이 있는 그룹: 거부 — rosters/rl 을 고칠 것
```
`--roster` 가 생성된 `roster.yaml` 이면 거부한다. `--members` 를 주지 않으면 예전과 똑같이 동작한다.

---

## 4. SMB 공유(smb.conf) 관리

새 팀 그룹은 `smb.conf`에 `[team-x]` 공유가 있어야 SMB에 노출된다.
```sh
./usersync shares                  # 생성될 [homes]+[team-*] 블록을 미리보기(무변경)
sudo ./usersync shares --write     # smb.conf의 마커 블록에 반영(testparm 검증 + .bak 백업)
sudo ./usersync shares --reload    # 위 + smbd reload
```
- usersync는 `# >>> usersync-shares >>>` … `# <<< usersync-shares <<<` **마커 사이만** 관리한다. 그 밖의 수동 설정은 건드리지 않는다.
- testparm 검증에 실패하면 원본을 그대로 두고 중단한다.

### 4.1 `[global]` 오버라이드 드롭인 (관측성 튜닝)

이미지가 굽는 `[global]`은 최소값만 담는다. 전체 `smb.conf`를 통째로 마운트하지 않고 **몇 개 파라미터만 얹으려면**, `usersync-smb` 엔트리포인트가 시드하는 `[global]` 끝에 Samba의 `include`가 걸려 있다. 파일을 그 경로에 두면 그 값이 위의 기본값을 **재정의**하고, 파일이 없으면 Samba가 조용히 무시한다(항상 걸려 있어도 안전).

- 기본 경로: **`$USERSYNC_CONFIG_DIR/smb.global.conf`**(기본 `/etc/usersync/smb.global.conf`) — roster.yaml과 같은 설정 마운트라 별도 볼륨이 필요 없다. `SMB_GLOBAL_INCLUDE` 환경변수로 옮길 수 있다.
- **최초 부팅 때만** 시드된다(`smb.conf`가 이미 있으면 손대지 않음). 기존 배포에 넣으려면 컨테이너의 `/etc/samba/smb.conf`를 지우고 재시작하거나, 그 파일의 `[global]` 끝에 `include = …` 한 줄을 직접 추가한다.
- 변경은 config reload로 반영된다(`usersync watch --reload-smb`가 이미 돌고 있음).

컨테이너 밖에서 SMB를 관측할 때(예: `smbstatus`/profiling을 사이드카가 읽게) 흔히 얹는 값:

```ini
# /etc/usersync/smb.global.conf  ── [global]에 인라인으로 병합됨
lock directory = /run/obs/samba   # smbstatus·smbprofile.tdb를 마운트된 경로로 (tmpfs 유지)
max log size = 50000              # full_audit 로그 rotate 창을 넓혀 record 유실 방지
smbd profiling level = count      # 디렉터리 순회(readdir) 카운터 — full_audit가 못 잡는 것
```

> `lock directory`를 옮기면 `smbstatus`(주소→계정 매핑)와 profiling tdb가 컨테이너 밖에서 읽힌다 — 모니터링을 붙이려고 smbd를 재시작(=사이드카 추가)할 필요가 없어진다.

### 4.2 계정 캐시 — 재시작을 짧게 (`USERSYNC_ACCOUNTS_DIR`)

컨테이너의 `/etc/passwd`·`group`·`shadow`·`gshadow`는 이미지 파일이라, 캐시가 없으면 **재시작할 때마다 roster의 모든 계정을 처음부터 다시 만든다**(사용자마다 groupadd·useradd·usermod -G·usermod -L·smbpasswd -e, 약 0.2초씩). 그동안 smbd가 뜨지 않으므로 이 시간이 곧 SMB가 끊기는 시간이다.

- `USERSYNC_ACCOUNTS_DIR`에 **재시작을 넘어 남는 디렉터리**(hostPath·PVC)를 주면, 엔트리포인트가 usersync가 만든 항목(이미지에 없는 이름)을 그곳에 저장한다. 다음 시작 때 `apply` 전에 `/etc`로 되돌려 놓는다. 저장은 첫 `apply` 직후에 하고, 그 뒤로는 `watch`가 바꾼 것을 10초마다 따라간다.
- 실측(같은 이미지, 사용자 82·그룹 27, 4 CPU): 캐시가 없을 때 smbd까지 **17.3초**, 캐시를 되돌렸을 때 **0.1초**(roster 변경 없음), **0.4초**(1명 추가·1명 제거).
- **캐시일 뿐 정본이 아니다.** `apply`는 여전히 roster에 맞춘다. 낡거나 빠진 캐시는 시간만 더 들고, 형식이 깨진 캐시는 통째로 무시한다(경고 후 처음부터 만든다). roster에서 빠진 사용자는 `/etc`가 남는 일반 호스트와 똑같이 orphan으로 남고 SMB가 비활성된다(§5 삭제 없음).
- 이름이 겹치면 **이미지 쪽이 이긴다** — 이미지가 바뀌며 시스템 계정이 달라져도 낡은 캐시가 덮지 않는다.
- 네 파일을 호스트에서 **파일 단위로 바인드 마운트하면 안 된다.** shadow-utils는 `<파일>+`를 쓰고 원본 위로 rename하는데, 바인드 마운트된 파일 위로는 rename이 실패한다(`groupadd: failure while writing changes to /etc/group`). 그래서 이후의 모든 계정 변경이 깨진다. 캐시는 디렉터리 안의 일반 파일이다.
- 캐시 코드는 `deploy/accounts-cache.sh`에 있다. 시작 때 `usersync apply`를 도는 다른 이미지(darak 웹)도 같은 파일을 쓴다. **컨테이너 역할마다 디렉터리를 따로** 준다 — 계정 집합이 다른 두 컨테이너가 한 디렉터리를 쓰면 서로의 항목을 되돌려 놓는다.

### 4.3 넘겨받기 — 업데이트 때 445가 닫히는 시간을 0.1초 아래로 (`SMB_HANDOFF=1`)

캐시가 있어도 `Recreate`는 옛 파드가 끝난 **뒤에** 새 파드를 만든다. 그래서 445는 컨테이너 생성·이미지 받기·기동만큼 닫힌다(캐시가 있을 때 ~1초, 새 이미지면 받는 시간이 더해진다).

`SMB_HANDOFF=1`이면 새 파드가 옛 파드 **옆에** 떠서, 시간이 걸리는 일(이미지 받기, 계정 apply, 공유, winbindd)을 옛 smbd가 아직 서비스하는 동안 끝낸다. 그다음 "준비됨"을 알리고, 옛 smbd가 139·445를 놓는 순간 smbd를 띄운다.

- **필요한 배포 설정:**
  - `strategy: RollingUpdate`, `maxSurge: 1`, `maxUnavailable: 0`.
  - 컨테이너에 **`ports:`를 적지 않는다.** hostNetwork에서 `containerPort`는 hostPort가 되어, 스케줄러가 같은 노드에 두 번째 파드를 놓지 않는다.
  - 프로브는 `smb-probe ready`(startup·readiness), `smb-probe live`(liveness)를 exec로 부른다. tcpSocket 445는 "아직 넘겨받기 전"과 "smbd가 죽었다"를 가르지 못한다. 그리고 앞의 상태에서 readiness가 **통과해야** 쿠버네티스가 옛 파드를 멈춘다.
  - 노드에 파드 두 개의 request가 잠깐 함께 들어갈 자리가 있어야 한다. 없으면 새 파드가 Pending으로 남고, 옛 파드가 계속 서비스한다(끊기지는 않는다).
- **실측**(yoko, 사용자 82·그룹 27, `rollout restart` 세 번, 노드에서 10ms 간격으로 LISTEN 을 봄): 445가 닫힌 시간 **28·67·68ms**. smbd 자체 기동은 0.07~0.08초다.
- **겹치는 몇 초 동안** 두 파드가 같은 tdbsam·폴더·quota에 적용할 수 있다. 실행 잠금(`/run/usersync.lock`)이 파드마다 따로라 서로 막지 않는다. 그러나 둘 다 같은 roster로 수렴하는 멱등 작업이고, 그 사이에 roster가 바뀔 때만 겹친다.
- **열린 파일은 여전히 끊긴다.** Samba는 persistent handle이 없어서, 클라이언트가 다시 연결하고 다시 연다. 넘겨받기는 그 틈을 줄일 뿐이다.
- 노드가 재부팅되는 경우처럼 옛 파드가 없으면 포트가 비어 있으므로 바로 smbd를 띄운다. `SMB_HANDOFF`가 없으면 지금까지처럼 바로 띄운다.

### 4.4 웹에서 바꾼 권한 — live overlay (`overlay:`)

git 경로(커밋 → 동기화 → ConfigMap → `watch`)는 반영까지 수십 초~분이 걸린다. 급하게 막아야 할 때 이걸 기다리지 않도록, roster 위에 **권한만 담는 얇은 레이어**를 하나 더 둔다.

```
roster.yaml (git)        선언. 계정·그룹·uid/gid 는 여기서만
  ⊕ roster.live.json     overlay. 권한만. darak 이 쓰고 usersync 는 읽기만
  = effective roster     usersync 가 적용하는 것
```

- `usersync.yaml` 의 `overlay: <경로>` 로 켠다(상대 경로는 `roster.yaml` 처럼 작업 디렉터리 기준). roster 를 읽는 **모든 명령**(`roster`·`plan`·`apply`·`audit`·`explain`·`shares`·`validate`·`watch`)이 같은 병합을 거친다. 설정이 없거나 파일이 아직 없으면 지금과 똑같다(generation 0).
- overlay 가 할 수 있는 것: `members`/`owners`/`readers` **추가·회수**(git 이 준 것도 회수한다 — 권한은 overlay 가 이긴다), 계정 **정지**(`disabled`). 그 밖에는 아무것도 못 한다 — 계정·그룹 생성, uid/gid, `anonymous`/`all`/`read_all`, `shares`, 정지 **해제**는 전부 git 으로만. 모르는 키가 있으면 파일 전체를 못 읽는 것으로 본다(roster 와 같은 strict 디코딩).
- 병합 순서: git roster 를 평소처럼 검증 → **회수를 먼저 전부** 적용(회수는 늘 유효) → 추가를 **하나씩** 적용하며 그때마다 검증, 실패한 추가는 되돌리고 보고. 한 줄이 잘못돼도 회수는 반드시 적용된다.
- 적용되지 않은 항목은 `issues` 로 보고한다(`roster` JSON 의 `source.issues`, 다른 명령은 stderr 경고): `dangling`(git 에서 지워진 그룹·사용자), `redundant`(git 과 이미 같음 — darak 이 다음 쓰기 때 정리), `invalid`(`all` 그룹의 members, 정지 외의 status, 검증 실패한 추가 등).
- **overlay 를 못 읽으면**(문법 오류, 빈 파일, 권한) git 만으로 적용하지 **않는다** — 그러면 회수가 풀린다. 명령은 실패하고, `watch` 는 마지막으로 적용한 상태를 유지한 채 오류를 보고한다.
- 파일 메타데이터는 건드리지 않는다. 바뀌는 건 그룹 멤버십·gshadow·뷰 마운트·tdbsam 플래그뿐이라 비용은 항목 수에 비례한다. overlay 를 통째로 잃어도 잃는 건 웹에서 준 권한뿐, 계정과 파일 소유(uid/gid)는 git 에 그대로 있다.

지금 무엇이 적용돼 있고 어디서 왔는지는:
```sh
./usersync roster --annotated      # effective roster 를 YAML 로, 항목마다 출처 주석(# git / # live · 누가 · 언제)
./usersync roster                  # 같은 내용을 JSON 으로 (groups[].live, users[].status_origin, source)
```

**`watch` 의 반영 보고와 세션 종료.** `watch` 는 roster·config 와 함께 overlay 파일도 감시한다(`--interval`, 기본 2초).
- `--status-dir <dir> --status-name <name>` 을 주면 매 cycle 끝에(성공이든 실패든) `<dir>/<name>.json` 을 원자적으로 쓴다: `{name, generation, roster_sha256, at, ok, error, closed_sessions}`. 실패한 cycle 에서는 `generation`/`roster_sha256` 이 **지금 실제로 적용된 상태**의 값으로 남는다. darak 은 이걸로 "웹 반영 ✓ · SMB 반영 ✓ · 세션 종료 ✓" 를 보여준다. 이미지 엔트리포인트는 `USERSYNC_STATUS_DIR`(과 `USERSYNC_STATUS_NAME`, 기본 `usersync-smb`)이 있으면 이 플래그를 붙인다.
- `--reload-smb` 에서는 **권한이 좁아진 사용자의 SMB 세션을 끊는다.** smbd 는 접속할 때 그룹을 고정하므로, 멤버에서 빼도 재접속 전까지 계속 접근된다. 직전에 적용한 effective 와 비교해 어떤 폴더에 대한 접근이 줄었거나(쓰기 → 읽기 → 없음, reader 그룹·`read_all` 포함) active 가 아니게 된 사용자를 골라, 그 사용자의 smbd 프로세스만 `smbcontrol <pid> shutdown` 으로 내린다(`smbstatus --json` 으로 찾는다). 클라이언트는 다시 붙으면서 새 그룹으로 접속한다. 첫 cycle 과 `--nss-only` 에서는 하지 않는다. 끊은 사용자는 `closed_sessions` 에 남고, 실패한 것은 다음 cycle 에 다시 시도한다.

---

## 5. 안전 규칙 (반드시 숙지)

| 규칙 | 의미 |
| --- | --- |
| **dry-run 우선** | 습관적으로 `plan` → 검토 → `apply`. |
| **삭제 없음** | `apply`는 비활성까지만. 삭제는 `purge`만. |
| **불가침 대역** | uid/gid < `system_floor`(≥1000)와 `protect` 범위는 어떤 경로로도 안 건드림. roster가 그런 id를 선언하면 하드 거부. |
| **범위 밖 처리** | manage에도 protect에도 안 드는 엔트리는 기본 거부. `--skip-out-of-scope`면 경고 후 그 줄만 건너뜀. |
| **멱등** | 같은 roster로 `apply` 반복 → 2회차부터 변경 0건. |
| **UID 재사용 금지** | 은퇴자는 지우지 말고 `disabled`/`reserved`로 남겨 번호를 예약. |

종료 코드: 성공 0, 거부(uid/gid 불일치 등 수동개입 필요) 비0 → CI/스크립트에서 감지 가능.

---

## 6. 자주 걸리는 것 (Troubleshooting)

- **`error: must run as root`** — `apply`/`purge`/`shares --write`는 root 필요. `sudo`로 실행.
- **`passwd`/`purge`에서 `flags ... at the behind of the arguments`** — 이 CLI는 **플래그를 positional 인자 앞에** 둬야 한다.
  - ✗ `usersync purge skim --yes`  ✓ `usersync purge --yes skim`
  - ✗ `usersync passwd skim --seed-file s`  ✓ `usersync passwd --seed-file s skim`
- **plan이 매번 `ensure-home`/`create-group`(folder)를 낸다** — 홈/그룹 폴더가 없거나 퍼미션이 어긋난 것. `apply`하면 `0700`/`2770 setgid`로 보정된다(멱등).
- **`... out of manage scope`로 거부됨** — 그 uid/gid가 `manage` 창 밖. 값을 고치거나, 무시하려면 `on_out_of_scope: skip`(또는 `--skip-out-of-scope`). 단 `< system_floor`/`protect`는 플래그로도 못 통과.
- **`duplicate uid`** — 다른(은퇴 포함) 항목이 같은 uid를 이미 점유. uid는 재사용 불가.
- **SMB 상태가 안 보임(비-root export)** — `pdbedit`는 root 필요. 비-root `export`는 유저/그룹만 출력하고 SMB 상태는 경고 후 생략한다.
- **reader 가 못 읽는다** — `usersync explain <팀>` 을 **그 서비스를 돌리는 컨테이너 안에서** 실행한다. 뷰는 마운트 네임스페이스 소속이라 밖에서 보면 원래 안 보인다. `NOT MOUNTED` 면 그 파드에서 `apply`(`--nss-only` 여도 된다)를 한 번 돌리면 된다.
- **`mount read-only view ...: operation not permitted`** — `CAP_SYS_ADMIN` 이 없다. 컨테이너면 `privileged: true`.
- **`refusing to mount a read-only view over ...: the directory is not empty`** — reader 그룹 폴더 안에 팀과 **같은 이름의 진짜 디렉터리**가 이미 있다. 마운트하면 그게 가려지므로 거부한다. 옮기거나 이름을 바꾼다.
- **`share-blocked … is not empty`** — 공유를 붙일 `at` 에 이미 파일이 있다. 옮기거나 `at` 을 바꾼다. `… does not exist` 면 빌려줄 `path` 가 없는 것이다(A 쪽에서 만들면 `watch` 가 1분 안에 다시 시도해 붙인다. 아예 usersync 가 만들게 하려면 `create: true`).
- **공유가 안 보인다** — `usersync explain <팀>` 을 그 서비스를 돌리는 컨테이너 안에서 실행한다(뷰와 같은 이유). 만료(`until`)가 지났으면 `expired` 로 나온다.
- **provider 자동탐지 실패** — `provider: auto`가 `useradd`→`adduser`→`pw` 순으로 찾는다. 없으면 `provider:`로 명시.
- **`read overlay "…" (not falling back to the roster alone …)`** — overlay 파일이 있는데 못 읽는다(문법 오류·빈 파일·모르는 키). 일부러 git 만으로 돌지 않는 것이다(회수가 풀리므로). 파일을 고치거나, overlay 를 버릴 생각이면 파일을 **지운다**(없는 파일 = overlay 없음). `watch` 는 그동안 마지막 상태를 유지한다.
- **`warning: overlay entry not applied: …`** — overlay 의 그 줄만 적용되지 않았다(§4.4 issues). 나머지는 적용됐다.
- **`rosters/<x>: no group "<x>" is declared in roster.base.yaml`** — `rosters/` 에 그룹 이름이 아닌 파일이 있다(오타, 확장자, README, `.orig` 등). 그룹 이름과 정확히 같은 파일만 둔다.
- **`rosters/<그룹>:<줄>: "…" is not a user declared in roster.base.yaml`** — 멤버 파일의 이름이 base 의 `users` 에 없다. 계정을 먼저 base 에 추가한다(관리자 몫).
- **``group "<그룹>" also has `members` in roster.base.yaml``** — 멤버를 파일로 옮기면서 base 에서 `members` 를 지우지 않았다. 한쪽만 둔다.
- **`render --check`: `roster.yaml is not the render of …`** — `roster.yaml` 이 원본과 맞지 않는다(직접 고쳤거나 렌더를 안 했다). 출력된 diff 를 보고 `usersync render … > roster.yaml` 로 다시 만든다.
- **`refusing to apply: mode is "audit"`** — 설정이 계정 소유권을 디렉터리 서비스에 넘긴 상태(§3.7). 의도한 것이면 `usersync audit`을 쓰고, 소유권을 되찾으려면 `usersync.yaml`의 `mode`를 `manage`로 되돌린다.

---

## 7. 배포 체크리스트 (§plan.md §13과 동일)

- [ ] `plan`이 무변경 상태에서 0건
- [ ] 신규 유저: `id`가 UPG(gid=uid)+보조그룹 정확, 홈 `0700 user:user`, 셸 nologin, `passwd -S`가 `L`, `pdbedit -L`에 활성
- [ ] SMB로 자기 홈 접근 OK, **다른 홈 `NT_STATUS_ACCESS_DENIED`**, SSH 불가
- [ ] 그룹 폴더 `2770` setgid, 팀원이 만든 파일이 팀 그룹 소유
- [ ] 유저 제거 시 `smbpasswd -d`만·홈 유지 / 재추가 시 재활성
- [ ] uid/gid<1000·범위 밖 → 하드 거부
- [ ] 같은 seed로 `usersync passwd`가 초기 비번 재현
