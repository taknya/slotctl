# slotctl

並列のsession（人・Codex・Claude Codeとそのサブエージェント）が、開発用の実行環境（DB・server・Simulatorなど）を「枠」として借りて、期限つきで使い、返すためのCLIである。

## なぜ必要か

### 背景

AIのcoding agentを並列に動かして開発すると、1台のmachineで、いくつものsessionが同時に作業する。各sessionは、git worktreeで作業場所を分ける。作業場所は安く増やせるが、動かして確かめるための実行環境（DB・Web server・Simulatorなど）は重い。1組で数GBのmemoryと、数十秒の起動時間を使う。

### 問題

実行環境を「worktreeごとに1組」持たせると、次のことが起きる。

- **増え続ける。** worktreeは、agentのツールが作ったり消したりする。sessionの数だけ実行環境が生まれ、上限が無い。
- **終わりが分からず、残る。** sessionのアーカイブ、agentの強制終了、machineのスリープでは、終わりの知らせが届かないことがある。知らせを頼りに片付けると、持ち主のいない実行環境が残り、memoryとportを使い続ける。
- **後から探して片付ける仕組みが膨らむ。** 残った物を見つけて回収する処理を足すと、ツールの振る舞いが変わるたびにどこかが漏れ、直しが続く。

### 解決すること

slotctlは、実行環境を「worktreeの持ち物」から「machineが持つ、数の決まった枠」に変える。

- **数に上限がある。** 枠の数はmachineの設定でproject・poolごとに決める。実行環境は、枠の数より増えない。
- **終わりの知らせに頼らない。** 借りた枠には期限があり、ハートビート（hookから`renew`）で延びる。通常、連絡が途絶えた枠は、`acquire`または`reclaim`が中身を止めて空ける。poolごとに自動回収を無効にできる。
- **期限切れでも延長できる。** 誰も借りに来ず、`reclaim_after`も過ぎていなければ、期限切れの枠もそのまま使え、ハートビートで延長できる。
- **何が起きたかを後から確かめられる。** 貸し出し・返却・回収を記録に残す。

## しくみ

- projectは、pool（枠の種類）ごとに数の決まった枠を持つ。全poolの名前は`<project>-<pool>-<番号>`である。
- 期限はハートビート（`renew`）で「今＋ttl」に延びる。
- `acquire <pool>`は、同じholderの枠を延長するか、自動回収対象の全poolの期限切れを片付けてから最小番号の空き枠を貸す。
- `reclaim`は、自動回収対象の全poolで最後のハートビートから`reclaim_after`たった枠を片付ける。
- 枠の中身はprojectのcommandが扱う。slotctlはDB・Docker・Simulatorの知識を持たない。`down`が成功した枠だけを空きにする。
- `down`は状態DBのtransactionの外で走らせ、`down_timeout`（既定5分）を超えたらprocess groupごと止めて失敗にする。固まった`down`が、他のprocessの`acquire`・`status`・`renew`を止めることはない（「downの実行とtimeout」）。
- 状態はmachineに1つのSQLiteにあり、出来事は記録（JSON Lines）に残る。

単一のGo binaryで、SQLiteはpure-Go（`modernc.org/sqlite`）。

## 安全に使うために

- **信頼できるrepositoryの中でだけ使う。** `acquire`・`release`・`reclaim`は、cwdから上の階層で見つけた`slotctl.toml`の`up`・`down`を、`sh -c`でそのまま実行する（npmのscriptsやMakefileと同じ性質）。信頼できないrepositoryの中で打つと、そのrepositoryが書いたcommandが、あなたの権限で動く。
- **秘密はmachineの設定に置き、記録には残らない。** machineの設定の`env`に書いた値は、commandのenvとして渡すだけで、記録（`events-*.jsonl`）には書かない。commandの出力も記録には入らない（画面のstderrへ流れる）。
- **状態と記録は、自分だけが読める。** 状態のdirectoryは`0700`、`state.db`と記録のfileは`0600`で作る（借り手のpathなどを、同じmachineの他の利用者に見せないため）。

## 入れ方

[Releases](https://github.com/taknya/slotctl/releases)に、darwin・linux（arm64・amd64）のbinaryを置いている。Goは要らない。

miseで版を固定するなら、repositoryの`mise.toml`に書く。

```toml
[tools]
"github:taknya/slotctl" = "0.8.0"
```

Goがあれば`go install`でも入る。

```sh
go install github.com/taknya/slotctl/cmd/slotctl@latest
```

`v*`のtagをpushすると、CI（`.github/workflows/release.yml`）がtestを通してからbinaryを作り、Releaseに置く。

slotctl自体の開発では、Goの版は`mise.toml`が決める。手元で試すときは次を使う。

```sh
mise install
mise exec -- go build -o slotctl ./cmd/slotctl
```

## 用語

| 語 | 意味 |
| -- | -- |
| project | `slotctl.toml`の`project`。枠を共有する単位。 |
| pool | 枠の種類。枠の数・port・`up`・`down`をそれぞれ持つ。 |
| 枠 | poolが持つ、1からの番号のついた使い場所。名前は`<project>-<pool>-<番号>`。 |
| holder | cwdのgit worktreeの実path。gitの外ならcwdの実path。 |
| lease | holderが枠を借りている記録。期限を持ち、1つのpoolでは1枠まで借りられる。 |
| ハートビート | `renew`で最後の連絡時刻と期限を更新すること。 |

## 設定

### projectの設定（`slotctl.toml`）

poolに対する操作（`ports`・`up`・`down`）と、全pool共通の`lease`を定義する。cwdから上へ辿って最初に見つかる`slotctl.toml`を使い、repositoryにcommitする。

```toml
project = "myapp"

[lease]
ttl = "10m"                  # ハートビートで「今＋ttl」にする。既定10m
reclaim_after = "30m"        # 最後のハートビートから回収まで。既定30m
down_timeout = "5m"          # downを打ち切るまで。既定5m。1秒以上

[pools.dev]
ports = ["web", "db"]        # 枠ごとに割り当てるportの名前
# up = "..."                # 任意。新しく借りたときに走るcommand
# 借りるだけにする場合はupを省き、必要なものを利用者が起動する。
down = "bin/dev slot down"   # 枠の中身を全て止める
# reclaim_after = "never"   # 任意。手動releaseまで自動回収しない
# down_timeout = "10m"       # 任意。このpoolだけdownのtimeoutを変える（[lease]の値より優先）

[pools.billing]
down = "bin/dev slot down"
```

poolは`[pools.<名前>]`で宣言する。名前は`^[a-z][a-z0-9-]*$`で、全poolに同じ規則が適用される。`up`・`down`・`ports`・`down_timeout`・`reclaim_after`は省略できる。`ttl`・`reclaim_after`・`down_timeout`は1秒以上のdurationで、`ttl`と回収までの期間は全poolに共通。poolの`reclaim_after`には`"never"`のみ指定でき、省略すると共通設定に従う。`down_timeout`は`[lease]`が全poolの既定でpoolごとに上書きできる（timeoutを無くすことはできない）。未知のkeyは設定の誤りにする。`[slots]`・`[ports]`・`[commands]`は使えない。

### machineの設定（枠の定義）

`$XDG_CONFIG_HOME/slotctl/config.toml`（既定`~/.config/slotctl/config.toml`）。projectごとに、machineが持つpoolとその枠の数を定義する。

```toml
port_start = 12000            # projectの帯を割り当て始めるport（既定12000）
log_retention_months = 3      # 記録を残す月数（既定3）

[projects.myapp]
env = { MYAPP_HOME = "~/Development/myapp-local-state" }   # commandに渡すenv（先頭の~はHOMEに展開）

[projects.myapp.pools.dev]
slots = 3
[projects.myapp.pools.billing]
slots = 1
```

`slots`は1以上10以下の整数で、各poolに必ず書く。projectまたはpoolの節が無ければ、その枠は持たない。project・pool名はrepositoryの設定と同じ規則に従う。未知のkeyはエラーにする。`[projects.<project>] slots`は使えない。

節を書く入口は、利用者のprojectが用意するsetup scriptである。slotctlは自動では設定を書かない。`acquire`時にmachineのpool定義が無ければ、具体的な設定pathと書くべき節を案内して終了code 1になる。repositoryに操作の宣言が無いpoolは終了code 2になる。

### 置き場

| 種類               | 置き場                                                      |
| ------------------ | ----------------------------------------------------------- |
| 状態（`state.db`） | `$XDG_STATE_HOME/slotctl/`（既定`~/.local/state/slotctl/`） |
| 記録               | 状態と同じdirectoryの`events-YYYY-MM.jsonl`                 |
| machineの設定      | `$XDG_CONFIG_HOME/slotctl/config.toml`                      |

環境変数`SLOTCTL_HOME`を設定すると、状態・記録・machineの設定の置き場をそのdirectory1つに差し替える（testや試用向け）。

## port

portは、poolごとにmachineで空いている1000個の帯から割り当て、記録する。portの名前を持つpoolだけがportを持つ。

```text
port = 帯の先頭 + 100 × (slot − 1) + portの名前の順番
```

同じpoolの帯は変わらず、pool・projectどうしの帯は重ならない。projectは`slotctl.toml`の`project`名だけで識別する。repositoryを別の場所へ移しても、別のcloneから使っても、同じ名前なら同じ枠とport帯を使う。

## 命令

```text
slotctl acquire <pool> [--json]  poolの枠を借りる（pool必須）
slotctl renew                    holderの全poolの期限を延ばす
slotctl release [pool]           枠を返す（省略するとholderの全pool）
slotctl reclaim                  projectの全poolの古い枠を空ける
slotctl status [--json]          全poolの全枠の状態を出す
```

### acquire

状態DBのtransaction（`BEGIN IMMEDIATE`）で次の順に決める。

1. 同じholderのそのpoolの枠があれば延長して返す。commandも記録も走らせない。ただし、その枠が`down`中（または`down`が途中で終わったまま）なら、延長せず終了code 1で終わる（次の「downの実行とtimeout」）。
2. projectの自動回収対象の全poolの期限切れの枠を、それぞれ元のholderのenvとcwdで`down`して空ける（holderのdirectoryが無ければ、`slotctl.toml`のある場所をcwdにする）。`down`は、期限切れの枠に「down中」の印を付けてtransactionを閉じてから走らせ、終わったらtransactionを開き直して結果を反映する。他のprocessが`down`中の枠は、そのprocessに任せる。
3. 指定poolの空き枠から、最も小さい番号を貸す。`down`中の枠はleaseが残っているので貸さない。
4. 空きが無ければ終了code 3。そのpoolのholderと期限（`down`中の枠はその旨）を表示する。

期限切れの枠が無ければ、1〜4を1つのtransactionで行い、別のprocessへの二重割当を防ぐ。期限切れの枠があるときは、`down`の前後で2回に分かれるが、貸す枠の選択と記録は1つのtransactionの中で行うので、二重割当は起きない。

`down`が失敗した枠は貸出中のまま保持し、枠の名前と失敗の内容をstderrに出す。他に空きがあればそれを貸す。新しく借りたときだけ、任意の`up`を走らせる。`up`が失敗したらleaseを消して終了code 1で終わる。`up`にtimeoutは無い。

```text
$ slotctl acquire dev
slot: 1
name: myapp-dev-1
port: web=12000 db=12001
expires: 2026-09-29T14:10:00+09:00
```

`--json`はproject・pool・slot・name・holder・ports・expires_atを返す。

### renew

holderの全poolの最後のハートビートを今にし、期限を「今＋ttl」にする。期限切れでも延長できる。leaseが無ければ何もせず0で終わる。commandも記録も走らせない。`slotctl.toml`が無い場所でも0で終わる。

### release

poolを指定すればそのpoolの、省略すればholderの全poolの枠を返す。各枠の`down`が成功してからleaseを消す（`down`は状態DBのtransactionの外で走らせ、`down_timeout`で打ち切る）。失敗（timeoutを含む）した枠は保持し、他の枠の返却は続ける。別のprocessが`down`中の枠は二重に走らせず、失敗として知らせる。枠の名前と失敗の内容をstderrと記録へ出し、終了code 1で終わる。次の`release`・`acquire`・`reclaim`で再試行できる。machineから消えたpoolもrepositoryに操作が残れば返せる。repositoryから操作の宣言が消えたpoolのleaseは、`down`を実行できないため保持して知らせる。返す枠が無ければ何もせず0。`slotctl.toml`が無い場所でも0で終わる。

### reclaim

引数は取らない。`reclaim_after = "never"`のpoolを除き、projectの全poolで、最後のハートビートから`reclaim_after`以上たった枠を、使っている最中でも`down`して空ける。空ける枠が無ければ出力も記録もなく0で終わる。holderのdirectoryが無い枠も、`slotctl.toml`のある場所をcwdにして`down`し、成功すれば空ける。`down`が失敗（timeoutを含む）した枠は保持し、失敗を知らせて終了code 1で終わる。他の枠の回収は続け、次回に再試行する。別のprocessが`down`中の枠は、そのprocessに任せて何もしない。`slotctl.toml`が無い場所では0で終わる。

### status

machineが定義する全poolの枠と、保持している貸出中の枠をpool名順・番号順で表示する。repositoryに操作の宣言が無いpoolも表示し、`OPERATIONS`列に未定義（downなし）を示す。JSONでは`operations_defined`で表す。`RECLAIM`列は自動回収の`auto`か`never`を示し、JSONでは回収しないpoolに`never_reclaim: true`を付ける。

枠の数を減らしても上位番号の貸出は残り、返却・回収後に消える。poolを削除した場合も貸出は残り、空きを作らない。machineに定義も貸出も無ければ空一覧で成功する。増やした枠は次の`acquire`から使える。

`down`中の枠は`lent`のまま、JSONでは`"downing": true`（表では`lent（down中）`）で示す（`downing`は`down`中でなければ出ない）。

状態は次の2つである。期限を過ぎた貸出中の枠も`lent`として、その期限を表示する。`never`のpoolはttlを過ぎても他のholderに貸されず、同じholderの`acquire`・`renew`は期限を延長する。手動の`release`で返す。

| 状態 | 意味 |
| -- | -- |
| `lent` | 貸出中 |
| `free` | lease無し。中身は止まっている |

## downの実行とtimeout

`down`は、状態DBのtransactionを握らずに走る。固まった`down`（たとえば応答しないSimulatorの停止）が、同じmachineの他のprocessの`acquire`・`release`・`renew`・`status`を、状態DBのlock待ち（`busy_timeout`の15秒）で失敗させないためである。v0.6.0までは、`down`が`BEGIN IMMEDIATE`のtransactionの中で、時間の上限なしに走っていた。

1. transactionの中で、対象のleaseに「down中」の印（`down_started_at`）を付けてcommitする。
2. transactionの外で`down`を走らせる。`down_timeout`（pool → `[lease]` → 既定5分）を超えたら、commandのprocess groupにSIGTERMを送り、3秒たっても終わらなければSIGKILLを送る（孫processまで止める）。killしても終わらないprocessは、待つのをやめる。
3. 新しいtransactionで結果を反映する。成功ならleaseを消す。失敗なら、leaseは貸出中のまま残し、印だけを消す。

印が付いている間の振る舞い。

| 場面 | 振る舞い |
| -- | -- |
| 他のholderの`acquire` | その枠は使用中として飛ばす（再利用しない）。`down`を二重に走らせない |
| 他のprocessの`reclaim`・`acquire`の掃除 | その枠に触れない |
| `release`（同じholder） | 二重に走らせず、`down`中だと知らせて終了code 1 |
| `acquire`（同じholder） | 延長せず、返却中だと知らせて終了code 1 |
| `renew` | 今までどおり期限を延ばす（`down`の結果は変わらない） |

`down`が失敗した場合（timeoutを含む）。

| 項目 | 振る舞い |
| -- | -- |
| lease | 貸出中のまま残る。「down中」の印は消え、次の`release`・対象となる`reclaim`・`acquire`が`down`をやり直す |
| 記録 | `down`、続けて`release`または`reclaim`が`ok: false`で、`error`に原因が入る。timeoutは`error`が`timeout（5m0s）を超えたので…`で始まる |
| 画面 | stderrに枠の名前と原因 |
| 終了code | `release`・`reclaim`は1。`acquire`は、他に空きがあれば成功、なければ3（`down`の失敗はstderrに出る） |

`down`を走らせたslotctl自体が途中で消えた（kill -9・電源断など）ときは、印が残る。印は`down_timeout`＋約1分（余裕）を過ぎると古いとみなされ、次の`release`・対象となる`reclaim`・`acquire`が`down`をやり直す。それまでは、別のprocessは、その枠を`down`中として扱う。

state.dbの版（schema 3）は、この変更で変えていない。`leases`に、既定値0の列`down_started_at`を足すだけである（新しい版のslotctlが最初に開いたときに足す）。v0.6.0以前のslotctlも同じstate.dbを使い続けられるが、その版は印を知らず、従来どおり`down`をtransactionの中で走らせる。

## commandに渡すenv

`up`・`down`は、そのpoolのcommandである。holderのworktreeをcwdにして`sh -c`で走る（`down`は、timeoutで止められるよう新しいprocess groupで走る）。ただし、`down`でholderのdirectoryが無いとき（worktreeを消された後の回収など）は、`slotctl.toml`を見つけた場所（呼んだ側のworktree）をcwdにして走る。`SLOTCTL_HOLDER`は元のholderのままである。`down`は、holderのdirectoryの中身に頼らず、枠の名前・番号・portなどのenvだけで止める物を決める約束にする。commandの出力はstderrへ流れる（`acquire --json`のstdoutを汚さない）。

| 名前                          | 値                              |
| ----------------------------- | ------------------------------- |
| `SLOTCTL_PROJECT`             | project名                       |
| `SLOTCTL_POOL`                | poolの名前 |
| `SLOTCTL_SLOT`                | 枠の番号                        |
| `SLOTCTL_NAME`                | 枠の名前（`<project>-<pool>-<番号>`） |
| `SLOTCTL_HOLDER`              | holderのpath                    |
| `SLOTCTL_PORT_<名前の大文字>` | そのpoolのport。例：`SLOTCTL_PORT_WEB` |
| machineの設定の`env`          | `[projects.<name>] env`の各項目 |

`down`には、止める枠のholderの値が渡る。

## 終了code

| code | 意味                                                                        |
| ---- | --------------------------------------------------------------------------- |
| 0    | 成功                                                                        |
| 1    | その他の失敗（`up`の失敗、`release`・`reclaim`の`down`の失敗とtimeout、`down`中の枠への`acquire`・`release`、設定・DBの誤りなど）     |
| 2    | 使い方の誤り（未知の命令・flag・pool、pool未指定の`acquire`、`acquire`・`status`で`slotctl.toml`が無い） |
| 3    | poolに空きが無い（`acquire`）                                               |

## 記録

`$XDG_STATE_HOME/slotctl/events-YYYY-MM.jsonl`にJSON Linesで追記する。

```json
{"at":"2026-09-29T14:00:00+09:00","event":"down","project":"myapp","pool":"dev","slot":1,"holder":"/work/a","ok":true,"ms":820}
{"at":"2026-09-29T14:00:00+09:00","event":"reclaim","project":"myapp","pool":"dev","slot":1,"holder":"/work/a","trigger":"acquire","ok":true,"ms":825}
{"at":"2026-09-29T14:00:01+09:00","event":"acquire","project":"myapp","pool":"dev","slot":1,"holder":"/work/b","ok":true,"ms":830}
```

| 項目 | 意味 |
| -- | -- |
| `at` | 時刻（RFC 3339） |
| `event` | `acquire`・`release`・`reclaim`・`up`・`down`。`renew`は書かない |
| `project`・`pool`・`slot` | 対象の枠。空きが無くて借りられなかったときは`slot`が無い |
| `holder` | 対象の借り手。`reclaim`では回収する枠の元のholder |
| `trigger` | `reclaim`で、きっかけの命令（`acquire`または`reclaim`） |
| `ok`・`ms`・`error` | 成否・所要ミリ秒・失敗の内容（`down`のtimeoutは`timeout（…）`で始まる） |

`acquire`は新しく借りたときと空きが無かったときに書く。回収の失敗も`reclaim`に書く。書くときに、今月を含む直近`log_retention_months`か月より古い記録を消す。

## やらないこと

- **processの管理**（起動・監視・再起動）。枠の中身は`up`・`down`が作り、slotctlは走らせるだけである。
- **期限の無い保持**。全てのleaseに期限がある。
- **timeoutの無い`down`**。`down_timeout`は必ずある（上限を無くす設定は無い）。
- **資源ごとの知識**（ngrok・emulator・Dockerなど）。資源の扱いは、poolの`up`・`down`に書く。
- **複数のpoolの枠を、1つのtransactionでまとめて借りること**。まとめて握る物は、1つのpoolにする。
- 待ち行列、worktree消滅時の回収、reset命令、launchd、サブエージェントの判定、machine全体の上限。

## hookの設定例

PreToolUseでは`renew`、Stopでは自分の`renew`に続けて全poolの`reclaim`、SessionEndでは`release`を呼ぶ。手動でのみ返すpoolでは、そのholderから自動`release`を呼ばないようにする。hookのwrapperは失敗しても終了code 0で終わり、`reclaim`で止められなかった枠の知らせだけをsessionへ出す。

### Claude Code（`.claude/settings.json`）

```json
{
  "hooks": {
    "Stop": [{ "hooks": [{ "type": "command", "command": "bin/slotctl-hook stop" }] }],
    "PreToolUse": [{ "hooks": [{ "type": "command", "command": "bin/slotctl-hook renew" }] }],
    "SessionEnd": [{ "hooks": [{ "type": "command", "command": "bin/slotctl-hook release" }] }]
  }
}
```

`bin/slotctl-hook`はprojectが用意するwrapperである。`stop`では`slotctl renew`の次に`slotctl reclaim`を呼び、`renew`では`slotctl renew`だけ、`release`では`slotctl release`を呼ぶ。

### Codex

Codexでも同じeventと命令の対応にする。hookの書式は各ツールの文書に従う。`renew`・`release`・`reclaim`は`slotctl.toml`の無い場所で何もせず0で終わる。

`acquire <pool>`は、session自身またはproject側のscriptが呼ぶ。枠の中身の扱いは`[pools.<名前>]`のcommandが決める。

## 開発

```sh
mise exec -- go vet ./...
mise exec -- go test ./...
```

```text
cmd/slotctl/        入口（薄い）。同時申請のtestはここでbinaryをbuildして行う
internal/config/    slotctl.tomlの探索、pool、machine設定、SLOTCTL_HOMEとXDGの解決
internal/store/     SQLite（schema・移行・transaction・projects・port帯・leases）
internal/lease/     acquire・renew・release・reclaim・statusの規則（時刻は注入）
internal/command/   up・downをenvつきで`sh -c`で走らせる
internal/eventlog/  JSON Linesの追記、月ごとのfile、ローテーション
internal/holder/    holderの識別
internal/ports/     portの帯と割り当て
internal/cli/       flag・出力・終了code
```

## ライセンス

[MIT License](LICENSE)。Copyright (c) 2026 taknya
