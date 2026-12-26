# KremS3

R2(핫)와 OCI Object Storage(콜드)를 S3 엔드포인트 하나로 묶는 계층형 스토리지 게이트웨이.
새 데이터는 R2에 쓰고, 식은 데이터는 OCI로 내린다. 설계는 [DESIGN.md](DESIGN.md).

## 빌드와 실행
```sh
go build -o krems3 ./cmd/krems3
cp krems3.example.yaml krems3.yaml   # 값 채우기
./krems3 check-config -config krems3.yaml
./krems3 serve -config krems3.yaml
```

### Docker (linux/amd64, linux/arm64)
```sh
docker run -d --name krems3 -p 9000:9000 -p 9001:9001 \
  -v $PWD/krems3.yaml:/etc/krems3/krems3.yaml:ro \
  -v krems3-data:/data \
  nyj5979/krems3:latest
```
- 컨테이너 안에서는 `listen: 0.0.0.0:9000`, `console.listen: 0.0.0.0:9001`로 둔다.
- SQLite 기본 경로는 `/data/krems3.db` (uid 65532로 돈다).
- 태그: `1.2.3`(git 태그 `v1.2.3`), `latest`(가장 최근 릴리스). 이미지는 `v*` 태그를 push하면 [.github/workflows/release.yml](.github/workflows/release.yml)이 테스트 후 빌드해 올린다. 테스트만 도는 CI는 [.github/workflows/ci.yml](.github/workflows/ci.yml).

클라이언트는 일반 S3처럼 쓴다 (path-style):
```sh
export AWS_ENDPOINT_URL=http://10.0.0.10:9000 AWS_ACCESS_KEY_ID=app AWS_SECRET_ACCESS_KEY=...
aws s3 cp cat.jpg s3://images/photos/cat.jpg
aws s3 ls --recursive s3://images/
```

## 관리 콘솔
`krems3 serve`는 S3 포트와 별도로 관리 콘솔(웹 UI + JSON API)을 `console.listen`(기본 `:9001`)에서 연다. `off`로 끌 수 있다.
- 첫 계정: 콘솔 계정이 하나도 없으면 `admin`/`admin`을 만든다. 첫 로그인 때 비밀번호를 바꿔야 하고, 아이디와 표시 이름은 오른쪽 위 계정 메뉴에서 바꾼다. 모든 계정이 자기 아이디를 바꿀 수 있다.
- 통합 로그인(선택): `console.sso`에 authentik 같은 OpenID Connect 제공자를 적으면 로그인 화면에 버튼이 생긴다. 비밀번호 로그인도 그대로 쓸 수 있다.
  - 제공자에 등록할 리디렉션 주소는 `<console_url>/api/auth/sso/callback`이고, ID 토큰에 `preferred_username`, `name`, `groups`가 들어 있어야 한다.
  - `admin_groups`나 `viewer_groups`에 든 사람만 들어온다. 처음 로그인하면 계정이 생기고, 역할은 로그인할 때마다 그룹을 따른다.
  - 같은 아이디의 콘솔 계정이 이미 있으면 넘겨주지 않는다. 비밀번호로 로그인한 뒤 내 계정 → 통합 로그인에서 연결한다. 연결한 계정의 역할은 콘솔에서 정한 대로다.
- 역할: `admin`(전부), `viewer`(조회·다운로드만, 계정 관리와 설정 화면 제외)
- 객체 업로드·다운로드·삭제와 multipart 취소는 게이트웨이를 그대로 거친다 → 배치·용량·요청 한도·체크섬이 S3로 올릴 때와 같다. 다운로드도 읽기 요청 한도를 쓴다.
- 설정 화면은 비밀 값(`secret_key`, `secret_access_key`, DSN 비밀번호)을 가린다.
- **백엔드는 콘솔에서 등록한다** (대시보드 → 백엔드 → 백엔드 추가, admin만). OCI Object Storage, Cloudflare R2, 기타 S3 호환 중에서 고르면 엔드포인트와 무료 한도에 맞춘 용량·요청 한도가 미리 채워진다. 저장 전에 버킷에 목록 요청을 한 번 보내 연결을 확인하고, 바꾸면 재시작 없이 바로 반영된다.
  - hot/cold 계층도 백엔드마다 콘솔에서 정한다. 새 객체는 hot에 순서대로 먼저 쓰고 나머지는 남은 용량이 많은 cold부터 쓴다. 계층이 하나뿐이면(예: OCI만) hot/cold를 표시하지 않는다.
  - 이름은 바꿀 수 없다 (객체가 이 이름으로 위치를 기록한다). 객체·업로드·작업이 하나도 없을 때만 삭제할 수 있고, 버킷 안의 데이터는 지우지 않는다.
  - 시크릿 키는 DB에 AES-256-GCM으로 암호화해 저장한다. 키는 `KREMS3_SECRET_KEY`(base64 32바이트) 환경 변수나 `secrets.key_file`(기본 `./krems3.key`, 컨테이너에서는 `/data/krems3.key`, 처음 백엔드를 추가할 때 만들어진다)에 있다. **DB와 함께 백업해야 한다**: 키를 잃으면 백엔드 시크릿을 다시 입력해야 한다.
  - `krems3.yaml`의 `backends`도 계속 쓸 수 있다. 파일에 적힌 백엔드는 파일이 기준이라 콘솔에서는 읽기 전용으로 보인다.
- 실패한 작업: 백엔드가 살아나면 **재시도**한다. **버리기**는 백엔드를 건드리지 않고 작업만 잊으므로 복사본이 이미 없을 때만 쓴다. 남아 있는 복사본은 `sync`가 `lost`로 보고 `-apply` 때 DB로 되살린다 (지운 객체가 돌아옴).
- UI는 `internal/console/web`(Vite + React)에서 빌드해 바이너리에 넣는다. Docker 이미지는 자동으로 빌드하고, 로컬에서는:
  ```sh
  (cd internal/console/web && npm ci && npm run build)
  go build -o krems3 ./cmd/krems3
  ```
  UI를 빌드하지 않은 바이너리도 `/api`는 그대로 동작하고, 화면 대신 "UI not built" 안내가 나온다.
- UI 개발: `krems3 serve`를 띄워 두고 `cd internal/console/web && npm run dev` (Vite가 `/api`를 `localhost:9001`로 넘긴다)

## darak에서 옮기기
KremS3는 v0.4까지 darak이라는 이름이었다. 예전 이름도 계속 인식한다.
- 환경 변수 `DARAK_SECRET_KEY`, 파일 `darak.db`와 `darak.key`(새 이름의 파일이 없을 때), 크기 힌트 `darak-size`
- 직접 바꿔야 하는 것: 이미지(`nyj5979/krems3`), 컨테이너 안 설정 파일 위치(`/etc/krems3/krems3.yaml`)

## 지원하는 S3 API
- 버킷: ListBuckets, HeadBucket, GetBucketLocation, GetBucketVersioning(항상 꺼짐), ListObjects(V1/V2), ListMultipartUploads
- 객체: PutObject, GetObject(Range, If-*), HeadObject, DeleteObject, DeleteObjects, CopyObject, GetObjectTagging(항상 빈 태그)
- multipart: CreateMultipartUpload, UploadPart, UploadPartCopy, CompleteMultipartUpload, AbortMultipartUpload, ListParts
- presigned URL, aws-chunked 업로드(서명 청크·trailer 체크섬)

목록·HEAD·ListParts·ListMultipartUploads는 DB에서 답해서 백엔드 요청이 0건이다.

아직 없음: 리다이렉트, 티어링, drain (DESIGN.md 3·4단계).

### multipart 주의
- S3의 CreateMultipartUpload에는 전체 크기가 없어서, 그냥 올리면 백엔드에 `multipart.reserve`(기본 1GiB) 이상 남아 있어야 새 업로드를 받는다. aws cli는 8MB가 넘으면 multipart로 올리므로, 남은 용량이 1GiB 아래면 20MB짜리도 거절된다.
- 크기 힌트: 사용자 메타데이터 `krems3-size`(헤더 `x-amz-meta-krems3-size`, 바이트 수, 0~5TiB)로 전체 크기를 알려 주면 그만큼 남은 백엔드를 고르고 시작할 때 미리 예약한다. 조각은 그 예약에서 쓰고, 완료·취소하면 남은 예약을 해제한다. 값이 잘못되면 `400 InvalidArgument`.
  ```sh
  aws s3 cp big.bin s3://images/big.bin --metadata krems3-size=$(stat -c %s big.bin)   # macOS: stat -f %z
  ```
  SDK는 `Metadata: {"krems3-size": "<bytes>"}` (Go: `CreateMultipartUploadInput.Metadata`, 업로더는 `PutObjectInput.Metadata`). 힌트는 객체 메타데이터로 저장하지도 백엔드로 넘기지도 않는다 (작은 파일이라 PutObject로 가도 무시).
- 업로드가 도중에 (힌트가 없거나 힌트보다 커져서) 백엔드 용량을 넘으면 그 조각이 `507 InsufficientStorage`로 실패한다. 같은 키를 다시 올리면 1시간 동안 그 백엔드를 건너뛴다.
- CompleteMultipartUpload에 `x-amz-mp-object-size`를 보내면 목록에 든 조각 합계와 다를 때 `400 InvalidRequest` (아무것도 커밋하지 않음).
- R2는 마지막 조각을 빼고 모든 조각의 크기가 같아야 한다 (aws cli·SDK 업로더는 원래 그렇게 올린다).
- 끝내지 않은 업로드는 `multipart.ttl`(기본 7일) 뒤에 취소된다.

## sync (버킷 ↔ DB 대조)
```sh
./krems3 sync -config krems3.yaml            # 점검만
./krems3 sync -config krems3.yaml -apply     # 고치기
./krems3 sync -config krems3.yaml -backend r2 -v
```
- `orphan`: krems3가 쓴 복사본인데 아무것도 가리키지 않음 → `-apply`면 삭제
- `lost`: DB에 없는 키의 복사본 → `-apply`면 가장 최신(UUID가 큰) 것을 DB로 복구, 나머지는 orphan
- `conflict`: DB가 가리키는 것보다 **새로운** 복사본 → 오래된 DB 백업을 복원한 신호일 수 있어서 건드리지 않음
- `missing`: DB엔 있는데 바이트가 백엔드에 없음 → 보고만 함
- `foreign`: krems3가 쓰지 않은 파일 → 절대 건드리지 않음

`-apply`는 마지막에 `used_bytes`를 DB 기준으로 다시 계산한다.
목록 조회는 백엔드 요청(R2는 Class A, OCI는 1,000개당 1건)을 쓰고, 복구할 때는 객체마다 HEAD 1건을 쓴다.

## 테스트
```sh
go test ./...
# MySQL까지 (패키지가 같은 DB를 쓰므로 -p 1)
docker run -d --name krems3-test-mysql -e MYSQL_ROOT_PASSWORD=test -e MYSQL_DATABASE=krems3 -p 127.0.0.1:33306:3306 mysql:8.4
KREMS3_TEST_MYSQL_DSN='mysql://root:test@tcp(127.0.0.1:33306)/krems3' go test -p 1 ./...
```
