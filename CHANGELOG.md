# Changelog

版ごとの変更。形式は[Keep a Changelog](https://keepachangelog.com/ja/1.1.0/)に倣う。v0.6.0より前は[Releases](https://github.com/taknya/slotctl/releases)を見る。

## [0.8.0] - 2026-12-03

### 追加したこと

- poolに `reclaim_after = "never"` を指定すると、期限を過ぎても `acquire`・`reclaim` では回収せず、手動の `release` で返す。省略時は共通の設定に従う。pool単位の期間指定はできない。
- `status` に回収方針を表示し、JSONには回収しないpoolに `never_reclaim: true` を追加する。

## [0.7.0] - 2026-11-30

固まった`down`が、同じmachineの全てのprocessを止める問題の修正（SOL-2171）。

### 直したこと

- `down`を、状態DB（`state.db`）の`BEGIN IMMEDIATE` transactionの外で走らせる。
  v0.6.0では、`release`・`reclaim`・`acquire`の掃除が、`down`の間ずっとtransactionを握っていた。`down`の中の`simctl shutdown`などが固まると、他のprocessは`busy_timeout`（15秒）で諦めて「状態を得られません」になり、`acquire`は固まった`down`の終わりまで待たされた（実際に788秒・377秒・396秒待った）。
  - 走らせる前に、対象のleaseへ「down中」の印（`leases.down_started_at`）を付けてcommitし、終わってから結果を反映する。成功ならleaseを消し、失敗なら印だけ消してleaseは残す。
  - 印が生きている枠は、他のholderの`acquire`が再利用せず、`reclaim`・`acquire`の掃除と`release`が`down`を二重に走らせない。同じholderが`down`中の自分の枠を`acquire`すると、延長せず終了code 1で知らせる。
  - `status`は、`down`中の枠を`lent`のまま、JSONでは`"downing": true`、表では`lent（down中）`で示す。`acquire`の空き無し（終了code 3）の一覧にも「down中」と出す。
- `down`にtimeoutを付ける（必須。上限を無くす設定は無い）。
  - `[lease] down_timeout`（既定`5m`）と、poolごとの`[pools.<名前>] down_timeout`。1秒以上。
  - 超えたら、`down`のprocess groupにSIGTERM、3秒後にSIGKILLを送る（孫processまで止める）。killしても終わらないprocessは待たない。
  - timeoutは`down`の失敗として扱う。leaseは貸出中のまま残し（次の`release`・`reclaim`・`acquire`が再試行する）、記録の`down`と`release`・`reclaim`は`ok: false`で`error`が`timeout（…）`で始まり、`release`・`reclaim`は終了code 1。
- `down`を走らせたslotctlが消えて印が残った場合は、`down_timeout`＋約1分を過ぎると古い印とみなして、別のprocessが`down`をやり直す。

### 互換

- state.dbのschemaの版は3のまま。`leases`に`down_started_at INTEGER NOT NULL DEFAULT 0`を足すだけで、新しい版のslotctlが最初に開いたときに足す。v0.6.0以前のslotctlも同じstate.dbを使い続けられる（ただし、その版は印を知らず、従来どおりtransactionの中で`down`を走らせる）。
- `status --json`に`downing`（`down`中のときだけ）が増えた。既存の項目は変わらない。
- `down`は新しいprocess groupで走る（cwd・env・stdout/stderrは変わらない）。`up`は変わらず、timeoutも無い。
