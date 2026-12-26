# KremS3 설계

R2(핫)와 OCI-A/OCI-B(콜드)를 S3 엔드포인트 하나로 묶는 계층형 스토리지 게이트웨이.
새 데이터는 R2에 쓰고 R2에서 읽는다. 읽기가 적어진(식은) 데이터는 OCI로 내리고, OCI에서 다시 자주 읽히면 R2로 올린다.

## 왜 이렇게 나누나
| | R2 | OCI (계정당) |
|---|---|---|
| 용량 무료 | 10GB | 10GB |
| 요청 무료 | Class A(쓰기·목록) 100만, Class B(읽기) 1,000만 / 월 | 전부 합쳐 5만 / 월 |
| 아웃바운드 | 무료 | 10TB / 월 무료 |
| 넘으면 | 과금 (상한 없음) | 과금 → 0.01 SGD에서 킬 스위치 |

읽기 요청이 많은 데이터는 R2에, 거의 안 읽히는 데이터는 OCI에 둔다.

## 결정 사항
- 언어: Go. 바이너리 하나 + 하위 명령: `krems3 serve | sync | drain | migrate`
- 메타데이터 DB: `database.dsn`가 비어 있으면 SQLite(`./krems3.db`, `modernc.org/sqlite` — cgo 없음), `mysql://...`이면 MySQL 8 (HeatWave 포함)
  - 키 컬럼은 `VARBINARY(1024)` — S3 ListObjects 순서(UTF-8 바이트 순)와 일치, MySQL 인덱스 길이 제한 회피
- 읽기 경로 두 개
  - S3 API(`GetObject`): 게이트웨이가 백엔드에서 받아서 그대로 흘려줌 (SDK 호환)
  - 이미지용 HTTP(`GET /-/r/<bucket>/<key>`): R2에 있으면 302 리다이렉트, OCI에 있으면 흘려줌 (`/-/`는 S3 버킷 이름이 될 수 없어서 krems3 전용 경로로 씀. 헬스체크는 `/-/healthz`)
- multipart 업로드 지원
- 암호화·압축 없음 (DB를 잃어도 `sync`로 복구 가능해야 함)
- 메시지 큐(Kafka 등) 없음 — 작업 큐는 DB 테이블 (아래 "작업 큐" 참고)

## 저장 경로: `<bucket>/<폴더>/<UUIDv7>_<파일명>`
백엔드 버킷에는 원래 키가 아니라 파일명 앞에 쓰기마다 새로 만든 UUIDv7을 붙여 저장한다.
```
키 photos/2024/cat.jpg (가상 버킷 images)
→ images/photos/2024/0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b_cat.jpg
```
- 폴더 구조와 확장자가 그대로 남는다 (콘솔 탐색·폴더 단위 작업·다운로드 파일 형식 유지)
- UUID는 36자 고정이라 파일명에 `_`가 있어도 파싱이 모호하지 않다. 구분자는 Windows에서도 안전한 `_`
- UUIDv7은 시간순 → DB 없이 `sync`할 때 같은 키의 복사본이 여럿이면 UUID가 큰 쪽이 최신
- 사용자 키 최대 길이 = 1024 − (버킷명 + 1) − 37 바이트
- 덮어쓰기: 새 경로에 다 올린 뒤 DB 포인터를 한 트랜잭션으로 바꾼다. 읽는 쪽은 항상 완전한 옛 버전 또는 새 버전만 본다.
- 이동(티어링·비우기): 새 백엔드에 복사하면서 SHA-256을 대조 → 객체가 아직 읽은 경로를 가리킬 때만 포인터를 바꾼다(compare-and-swap). 그 사이 사용자가 덮어썼으면 포인터를 안 바꾸고 복사본을 버린다 → 새 업로드가 옛 데이터로 덮이는 일이 없음. 옛 복사본은 10분 뒤에 지운다 (방금 리다이렉트로 그 경로를 받은 사람이 있을 수 있음). LastModified와 ETag는 그대로다.
- 크래시: 중간에 죽으면 DB에 없는 경로만 남는다 → 고아로 판별해 안전하게 삭제.
- 복구: 파일명 앞 37자(UUID + `_`)를 떼면 원래 키 → `sync`가 버킷만 보고 DB를 다시 만든다.

## multipart
- 업로드는 고른 백엔드 하나의 multipart API로 그대로 넘긴다. krems3는 업로드와 조각(클라이언트에 보여 준 MD5 ETag ↔ 백엔드 ETag)을 기록한다.
- 조각 용량은 올라오는 순간 예약해 `used_bytes`에 넣는다. 완료하면 목록에 든 조각이 객체가 되고 나머지는 해제, 취소하면 백엔드가 버린 뒤 전부 해제.
- 전체 크기를 모르므로 백엔드에 `multipart.reserve` 이상 남아 있어야 새 업로드를 받는다. 도중에 넘치면 그 키는 1시간 동안 그 백엔드를 건너뛴다 (조각이 동시에 올라와서 크기 추정은 항상 모자람).
- 크기 힌트(선택): CreateMultipartUpload의 사용자 메타데이터 `x-amz-meta-krems3-size`(aws cli `--metadata krems3-size=N`, SDK `Metadata`). 있으면 `multipart.reserve` 대신 `quota − used ≥ 힌트`인 백엔드를 고르고 힌트만큼 시작할 때 예약한다. 없으면 위 규칙 그대로.
  - 예약은 먼저 업로드 ID로 된 intent(kind `upload`)로 잡고, 업로드 행을 넣는 트랜잭션에서 `multipart_uploads.reserved_bytes`로 옮긴다. 그 사이에 죽으면 stale intent로 회수, 행에 올라간 뒤엔 intent가 아니라서 sweep이 건드리지 않는다.
  - 조각은 남은 예약에서 먼저 가져가고(`intents.upload_bytes`), 모자란 만큼만 평소처럼 빈 용량에서 예약한다 (안 되면 507). 보내다 실패하거나 stale로 회수되면 가져간 몫은 예약으로 돌아간다.
  - 같은 번호 조각을 다시 올리면 옛 조각 크기를 해제하지 않고 예약으로 돌려준다 (힌트까지). 재시도로 생긴 중복이 뒤 조각의 자리를 빼앗지 않게.
  - 완료하면 남은 예약은 완료 트랜잭션에서 해제. 취소하면 (클라이언트든 `multipart.ttl`이든 `AbortUpload` 하나로) 남은 예약은 그 트랜잭션에서 바로 해제하고 (아무것도 보내지 않은 몫) 조각은 지금처럼 백엔드가 버린 뒤 해제.
  - 힌트 예약은 업로드 행·intent·조각 사이로 옮겨 다닐 뿐이라 어디서 죽어도 그 몫을 적게 세는 일은 없다 (많게 세는 건 완료·취소·stale 회수 때 풀림). 힌트는 메타데이터로 저장하지도 백엔드로 넘기지도 않는다.
- 완료 요청의 `x-amz-mp-object-size`가 목록에 든 조각 합계와 다르면 `400 InvalidRequest`, 아무것도 커밋하지 않는다.
- UploadPartCopy는 백엔드 서버 측 복사 대신 krems3를 거쳐 흘린다 → 조각 MD5를 알아서 S3와 같은 ETag를 돌려줄 수 있음.
- 취소는 `jobs`의 `abort-upload` 작업으로 재시도. 오래 멈춘 조각 예약은 삭제 작업 없이 그냥 해제 (조각은 최종 경로를 공유하므로 그 경로를 지우면 완료된 객체를 지울 수 있음). 힌트 예약에서 가져온 몫은 업로드가 살아 있으면 그 예약으로 돌아간다.

## sync
- 백엔드를 먼저 전부 나열하고 **그다음** DB 참조를 읽는다 → 나열 전에 쓰인 복사본은 이미 참조되어 있어서 진행 중인 것을 쓰레기로 오인하지 않음.
- DB가 가리키는 것보다 새로운 복사본은 conflict로 남겨 둔다 (오래된 DB 백업 복원 대비). krems3 형식이 아닌 파일은 손대지 않는다.
- 다른 프로세스(serve)와 동시에 돌 수 있다. 요청 카운터는 flush할 때 DB 합계를 다시 읽어 서로의 사용량을 반영한다.

## 데이터 모델 (초안)
- `objects(bucket, key, backend, path, size, etag, sha256, content_type, meta_json, created_at, updated_at, last_read_at)`
- `object_heat(bucket, key, day, read_count)` — UTC 날짜별 읽기 횟수. 메모리에서 모았다가 30초마다 upsert하고 `objects.last_read_at`도 같이 갱신. 가장 긴 `window`보다 오래된 날짜는 지운다
- `intents(id, backend, path, bytes, kind, created_at, upload_id, upload_bytes)` — 업로드 중인 용량 예약. 커밋 시 삭제. `upload_bytes`는 조각이 업로드 예약에서 가져온 몫
- `multipart_uploads(upload_id, bucket, key, backend, backend_upload_id, path, hint_bytes, reserved_bytes, created_at)` / `multipart_parts(...)` — `reserved_bytes`는 힌트 예약 중 남은 것 (`used_bytes`에 들어 있음)
- `usage(backend, period, pool, requests, egress_bytes, ingress_bytes)` — 월별 요청 한도
- `jobs(id, kind, backend, path, attempts, next_at, last_error, created_at)` / `jobs_dead(...)`
- `drains(backend, state, moved_objects, moved_bytes, last_error, started_at, updated_at)` — 행이 있는 동안 그 백엔드에는 새로 쓰지 않는다

## 작업 큐 (Kafka 대신 DB 테이블)
"옛 파일 지우기"는 DB 포인터 변경과 **같은 트랜잭션**으로 `jobs`에 넣는다 (transactional outbox).
워커가 `next_at`이 된 작업을 집어 실행하고, 실패하면 지수 백오프, 10번 실패하면 `jobs_dead`로 보내 관리 화면에 띄운다.
Kafka는 DB 트랜잭션에 참여할 수 없어서 "포인터는 바뀌었는데 삭제 작업은 유실" 같은 틈이 생기고, 작업량(분당 몇 건)에 비해 운영 부담이 크다.
마지막 안전망은 `sync`의 고아 탐지.

## 요청 한도 (1차 방어선)
백엔드마다 요청 풀을 정의하고, 요청 **보내기 전에** 한도를 확인한다. 삭제·abort는 세지만 막지 않는다.
- R2: `class_a`(PutObject, CopyObject, ListObjects, CreateMultipartUpload, UploadPart, CompleteMultipartUpload) / `class_b`(GetObject, HeadObject)
- OCI: `all` 하나
- 쓰기가 막히면 다음 백엔드로, 읽기가 막히면 `429 SlowDown`
- 목록(ListObjects)은 DB에서 답한다 → 백엔드 요청 0건

## 티어링 워커 (serve 안에서 주기 실행)
- 기본은 꺼짐. `tiering.enabled: true`일 때만 돈다. 읽기 횟수는 꺼져 있어도 모은다
- 내리기(R2→OCI): `created_at`이 `min_age` 이상 지났고 `window` 동안 읽기 `< max_reads`인 객체. 별도로 R2 사용량이 `high_watermark`를 넘으면 가장 식은 것부터 `low_watermark`까지 (삭제 대기 중인 복사본은 사용량에서 뺀다). 0바이트 객체는 용량이 안 줄어서 옮기지 않는다
- 올리기(OCI→R2): `window` 동안 읽기 `>= min_reads`, 옮긴 뒤에도 R2가 `high_watermark` 이하일 때
- 왔다 갔다 하지 않게: 올리기 조건을 만족하는 객체는 용량이 넘쳐도 내리지 않는다. `promote.min_reads >= demote.max_reads`, `promote.window <= demote.window`가 아니면 설정 오류
- OCI 대상 선택: 남은 용량 비율과 남은 요청 비율 중 작은 값이 가장 큰 쪽
- 이동은 월 요청 한도의 `request_reserve`(기본 20%)를 클라이언트 몫으로 남긴다. 단, 올릴 때 OCI에서 읽는 요청에는 적용하지 않는다 (한 번 읽어서 앞으로의 읽기를 줄이므로)
- 한 번에 백엔드·방향마다 최대 500개. 실패한 객체는 6시간 뒤에 다시 시도하고, 연속 3번 실패하면 그 회차를 멈춘다
- 5GiB가 넘는 객체는 multipart로 옮긴다
- 이동 비용: 내리기 = R2 GET 1 + OCI PUT 1, 올리기 = OCI GET 1 + R2 PUT 1

## 비우기 (drain)
- 백엔드를 빼기 전에 콘솔의 **비우기**나 `krems3 drain -backend NAME`으로 표시한다. 옮기는 일은 `serve`가 1분마다 하고, 명령으로 표시한 것도 1분 안에 알아챈다. 재시작해도 이어서 한다
- 표시한 순간부터 새 객체·복사·multipart 업로드는 다른 백엔드로 간다. 이미 시작한 multipart는 그 자리에서 끝난 뒤 옮긴다
- 대상: 같은 계층 먼저, 그다음 다른 계층. 티어링과 달리 `request_reserve`를 남기지 않는다 (사람이 시킨 일이므로)
- 자리가 없거나 요청 한도가 떨어지면 이유를 남기고 기다렸다가 이어서 한다
- 객체·업로드·예약·작업이 하나도 없으면 `drained`. 그 뒤에 콘솔에서 삭제하거나 `krems3.yaml`에서 뺀다

## 리다이렉트
- `mode: presign` — R2 S3 엔드포인트 presigned URL. 서명 시각을 TTL 단위로 고정해 같은 시간대엔 같은 URL → 브라우저 캐시가 먹힘
- `mode: public` — R2 버킷을 Cloudflare 커스텀 도메인에 공개. Cloudflare 캐시 히트는 Class B로도 안 잡힘
- `mode`가 없으면 게이트웨이가 흘려준다. 백엔드에 `Content-Encoding`을 저장하지 않으므로 그 헤더가 있는 객체도 흘려준다
- 302에는 `Cache-Control: no-cache`를 붙인다 → 덮어쓰거나 옮긴 뒤에도 옛 주소로 가지 않는다. 브라우저가 캐시하는 것은 R2의 응답
- 302 응답 시점에 읽기 횟수를 세고, 백엔드의 GetObject 한도에서도 1건을 뺀다 (브라우저나 Cloudflare 캐시로 끝난 요청까지 세므로 실제보다 많게 잡힌다)
- 서명 없이 읽을 수 있는 버킷은 `redirect.public_buckets`에 적은 것뿐이다. 나머지는 S3 요청처럼 서명(헤더나 presigned)이 있어야 한다
- HEAD는 DB에서 답한다

## 설정 예시
```yaml
listen: 10.0.0.10:9000
database:
  dsn: ""                       # 비우면 sqlite ./krems3.db
auth:
  keys:
    - access_key: app
      secret_key: ${KREMS3_APP_SECRET}
buckets: [images]
backends:
  - name: r2
    tier: hot
    endpoint: https://<account>.r2.cloudflarestorage.com
    region: auto
    bucket: krems3-hot
    access_key_id: ${R2_KEY}
    secret_access_key: ${R2_SECRET}
    quota_bytes: 9.5GiB
    unmetered: [DeleteObject, AbortMultipartUpload]
    request_pools:
      - {name: class_a, ops: [PutObject, CopyObject, ListObjectsV2, CreateMultipartUpload, UploadPart, CompleteMultipartUpload], limit: 900000}
      - {name: class_b, ops: [GetObject, HeadObject], limit: 9000000}
    redirect: {mode: presign, ttl: 1h}
  - name: oci-a
    tier: cold
    endpoint: https://<namespace-a>.compat.objectstorage.ap-chuncheon-1.oci.customer-oci.com
    region: ap-chuncheon-1
    bucket: krems3-cold
    quota_bytes: 9.5GiB
    request_pools: [{name: all, ops: ["*"], limit: 45000}]
  - name: oci-b
    tier: cold
    endpoint: https://<namespace-b>.compat.objectstorage.ap-chuncheon-1.oci.customer-oci.com
    region: ap-chuncheon-1
    bucket: krems3-cold
    quota_bytes: 9.5GiB
    request_pools: [{name: all, ops: ["*"], limit: 45000}]
redirect:
  public_buckets: [images]
tiering:
  enabled: true
  interval: 10m
  request_reserve: 0.2
  demote: {min_age: 168h, window: 720h, max_reads: 5, high_watermark: 0.8, low_watermark: 0.6}
  promote: {window: 168h, min_reads: 50}
```

## 단계
1. ✅ (2026-11-08) 뼈대: 설정, DB(SQLite/MySQL 마이그레이션), 백엔드 클라이언트, SigV4 인증(헤더 + presigned), PUT/GET/HEAD/DELETE/ListObjectsV2, `<UUIDv7>_파일명` 저장 경로, 용량 예약, 요청 한도
2. ✅ (2026-11-08) multipart(UploadPartCopy·ListParts·ListMultipartUploads 포함), 작업 큐(삭제·업로드 취소 재시도), `sync`
3. ✅ (2026-12-26) 리다이렉트 엔드포인트, 읽기 횟수 추적, 티어링 워커, `drain`
4. Prometheus 메트릭

테스트: 인메모리 S3(gofakes3) 백엔드 3개로 통합 테스트, SQLite·MySQL 둘 다.
