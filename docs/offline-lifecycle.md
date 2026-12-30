# 兩台設備離線更正、封存與遺忘實測

驗證同一位使用者的兩台設備共用一個私人 Git 庫時，離線修改、儲存與同步中斷、更正、封存、遺忘及重匯的結果（A07、A09、A14）。全部為合成資料。單項規則見 [memory-lifecycle.md](memory-lifecycle.md)、[git-sync.md](git-sync.md) 與 [memory-import.md](memory-import.md)。

2026-12-30，WSL，Go 1.27.5。

## 執行

```bash
go test -count=1 ./tests/offline-lifecycle
```

需要 Linux 或 macOS、Go 與 Git，在 Linux 約 1 分鐘，代管的 macOS 約 10 分鐘。原生 Windows 不編譯這個套件。以 root 執行時略過儲存中斷的測試。

- 每台設備是一組獨立的暫存目錄：家目錄、本機狀態目錄、記憶庫與專案的位置都不同，執行編譯後的 `munin`。
- 遠端是暫存目錄下的本機 bare repo。離線以移走它模擬。
- 兩台各有自己下載的同一份 Claude 匯出檔，位置不同，對話識別相同。
- 30 天的期限以指定的時間呼叫 `memory.RemoveExpired` 與 `memory.Recoverables` 核對，不更改系統時間。每日摘要以指定的日期寫入，包含跨年的兩天。

## 結果

| 情境 | 觀察結果 | 測試 |
|---|---|---|
| 辨認專案 | 兩台路徑不同，遠端網址分別為 https 與 ssh 寫法，得到相同的專案識別 | `TestOfflineEditsMeetWithoutLeaks` |
| 離線修改 | 獨立條目在兩台都生效。同一偏好以先到遠端的一方為現值，另一方待確認。使用者在一台決定後，另一台取得相同結果 | 同上 |
| 路徑與憑證 | 命令拒絕保存憑證。手寫在記憶庫的憑證與路徑留在原設備並說明原因。追蹤清單、遠端全部歷史與另一台的副本都沒有路徑、憑證與 `private/` 內容 | 同上 |
| 記憶檔案不能寫入 | 更正與遺忘都回報失敗，記憶庫不變，沒有留下復原紀錄 | `TestInterruptedStorageIsReportedAndResumed` |
| 只有 Git 不能寫入 | 回報檔案已保存、本機 Git 未完成、遠端尚未同步。另一台維持原有內容，恢復後續做 | 同上 |
| 遠端連不上或拒絕 | 本機已提交，遠端回報尚未同步，恢復後送達另一台 | `TestInterruptedRemoteIsReportedAndResumed` |
| 推送途中強制結束 | 遠端沒有收到內容，重新執行即送達，不需清理 | 同上 |
| 更正 | 兩台都只提供新值，深入查找也沒有舊值 | `TestLifecycleSurvivesSyncAndReimport` |
| 封存 | 兩台的日常讀取都不供應，深入查找都查得到 | 同上 |
| 遺忘，另一台先前已同步並匯入過，對話沒有新內容 | 兩台重複同步與重匯，正文與歷史索引都不再出現。同一份匯出檔的其他對話與之後新增的對話照常匯入 | 同上 |
| 30 天內復原 | 復原後條目版本與遺忘前相同，索引一併放回，另一台由同步取得 | 同上 |
| 期滿 | 期限前一分鐘仍可復原。期滿後移除 `forgotten.json` 與 `forgotten.key`，之後同步與重匯也不再出現 | 同上 |
| 一台遺忘，另一台離線修改 | 修改的一筆成為待確認，兩台的日常讀取都不供應，由使用者採用或捨棄。改適用範圍也算修改 | `TestForgetMeetsAnOfflineCorrection`、`TestForgetMeetsAnOfflineArchive` |
| 一台遺忘，另一台離線封存或搬檔，內容沒變 | 以遺忘為準，兩台的封存都不留原文，執行遺忘的電腦仍可復原。與誰先同步無關 | `TestForgetMeetsAnOfflineArchive` |
| 封存、遺忘、復原、徹底刪除與匯入成功 | 接著同步，另一台取得後即採用。離線或 Git 不能寫入時分別回報，不說成已同步。只列出、預覽與失敗時不同步 | `TestLifecycleCommandsSyncAfterSuccess` |
| 同一天各自更新進度 | 進度並列在同一筆摘要，合併後不再帶 `progress_sum`。遺忘概覽時這一筆保留，輸出列出識別與版本，照做後兩台都清除 | `TestForgettingAnOverviewListsTheMergedDaily` |

## 遺忘的對話與另一台的重匯

遺忘已同步的對話內容時，移除的那一次提交會留下只有雜湊的[排除標記](memory-lifecycle.md#排除標記)，一個對話一個。另一台的匯入、Keeper 使用的索引重建與歷史查閱都採用。乙機的 `history_import` 除了另外註明都是 `full`，同步的內容除了另外註明都是預設。

| 情形 | 結果 | 測試 |
|---|---|---|
| 甲機遺忘並同步後，乙機第一次匯入，或之後才接入的設備 | 不列出，不建索引，不提供原文。同一份匯出檔的其他對話照常 | `TestForgottenChatStaysGoneOnTheOtherDevice` |
| 乙機在遺忘以前離線建了自己的索引，或對話有新訊息 | 索引停止提供，檔案不變。新訊息也不匯入 | 同上 |
| 標記還沒到達乙機 | 照舊提供原文，可用對話識別自行排除 | `TestBeforeTheMarkArrives` |
| 乙機的 `history_import` 為預設的 `index` | 不為遺忘的對話建立索引。復原後恢復 | `TestIndexOnlyImportFollowsTheMark` |
| 乙機改過索引 | 修改保留。改過正文的仍查得到，只改範圍的停止提供 | `TestEditedIndexSurvivesTheMark` |
| 甲機遺忘後復原 | 標記移除，兩台恢復索引並可再匯入 | `TestForgetAndRestoreOnBothDevices` |
| 兩台遺忘同一筆，其中一台復原，兩台都再次同步 | 條目回到兩台，**兩台都仍不匯入，也不提供索引**，直到另一台也復原 | 同上 |
| 兩台各遺忘同一對話的不同條目，或同一台遺忘兩筆 | 可以先復原其中一筆，不互相等待。全部復原後才恢復匯入與索引 | 同上、`TestTheLastRestoreReleasesTheMark` |
| 三台都遺忘，依序復原 | 直到最後一台復原，三台才恢復匯入 | `TestThreeDevicesAgree` |
| 徹底刪除或期滿 | 永久排除，另一台復原也不解除 | `TestPermanentExclusionOutlivesLaterRestores`、`TestPurgeEndsEveryClaimOnTheChat` |
| 還沒同步就復原，或復原後又遺忘 | 復原後這台立刻可再匯入，已取得其他設備的提交時也一樣。又遺忘則照樣排除 | `TestRestoreBeforeTheNextSync`、`TestFetchedCommitsDoNotUndoARestore` |
| 一台復原並同步後，另一台才遺忘 | 以另一台的遺忘為準，先復原的一台不再移除標記 | `TestTheMarkIsReleasedOnlyOnce` |
| 遺忘中斷後重做，或以 `--clean-history` 整理過歷史，之後復原 | 標記照常移除 | `TestRedoneForgetStillReleasesTheMark`、`TestCleanedHistoryStillReleasesTheMark` |
| 一次復原多筆 | 移除的標記不算大量刪除，不另外詢問 | `TestRestoringManyIsNotAMassDeletion` |
| 匯入、保存或調整範圍等待寫入時，同步取得標記 | 以標記為準，不保存也不建索引 | `memory` 套件的 `TestMarksSyncedWhileWaitingAreRespected` |
| 遺忘後、同步前中斷 | Keeper 的核對仍判定需要同步，標記與移除一起送出 | `TestInterruptedForgetIsSyncedByKeeper` |
| 兩台都只同步正式記憶（`memory-only`） | 標記仍同步，歷史索引不進 Git | `TestExclusionFollowsMemoryOnly` |
| **沒有 Git、沒有設定遠端** | 匯入、索引與原文照常，不能執行 Git 時也一樣。`.git` 是目錄、檔案或連結的工作樹時都認得 | `TestMarksNeedARemote` |
| 遠端的段落前有 BOM、與其他段落同一行、大寫，或寫在工作樹的設定 | 認得有遠端，標記有效 | 同上 |
| 設定檔不見或沒有任何項目 | 看不出有沒有遠端，標記照樣有效 | 同上 |
| 沒有遠端，而設定檔沒有版本欄位，或有空的、註解掉的、沒有啟用的遠端 | 匯入與原文照常，不能執行 Git 時也一樣 | 同上 |
| 設定檔引用其他設定檔（`include`、`includeIf`），包含引用的位置經過連結再回到上層 | 不解析被引用的檔案，由 Git 判斷：有遠端時標記有效，沒有時照常。**不能執行 Git 時停止並說明，即使沒有遠端** | 同上 |
| 各種設定檔的寫法，以及隨機組合 | 判定沒有遠端時，`git remote` 的結果都相同。不一致的只有交給 Git 的那些 | `memory` 套件的 `TestRemoteConfiguredAgreesWithGit`、`TestRandomConfigsAgreeWithGit` |
| 分支的資料夾中有 Git 不看的名稱（`.` 開頭、`.lock` 結尾），連到記憶庫以外或讀不到 | 不跟隨也不開啟，不影響匯入 | `TestRefCheckStaysInsideTheLibrary` |
| 分支的資料夾是連結，不論其中讀不讀得到 | 不能確認列舉完整，停止並說明 | 同上 |
| 分支的各種損壞與存放方式（合併存放、reftable、附加的工作樹） | 沒有停止時，`git for-each-ref` 列出的就是全部分支 | `memory` 套件的 `TestBranchListingIsCompleteOrRefused`、`TestBranchListingAcceptsOtherLayouts` |
| 先在沒有遠端時遺忘，之後才接上遠端 | 標記已在提交中，另一台照樣不匯入 | `TestMarksMadeBeforeTheRemote` |
| **設有遠端而不能執行 Git，設定檔讀不到，或分支、`HEAD` 損壞、不見、沒有讀取權限** | 匯入與原文停止並說明，查找不提供索引並列為缺口。日常讀取照常。已取得、還沒合併的分支讀不到時也一樣 | `TestUnreadableGitStopsImport`、`TestFetchedMarksCountBeforeTheyAreMerged` |
| 同上，記住與更正，包含引用對話而且設有存取限制的條目 | 照常完成 | `TestDailyWritesDoNotNeedMarks` |
| 設有隔離對象或受保護內容時，Git 的錯誤含有檔名 | 只列出原因的分類，不說出檔名 | `TestGitMessagesDoNotNameFilesWhenRestricted` |
| 只隔離平台，或只隔離對話所屬的專案 | 讀不到原文的對話，有沒有標記時的輸出完全相同 | `TestMarksSayNothingAboutOtherProjects` |
| 匯入紀錄讀不出來（格式錯誤、null、空檔、失效的連結、目錄） | 整個同步、匯入與復原停止，不提交也不推送。修好後補上標記 | `TestDamagedImportRecordStopsTheSync` |
| 資料夾中標記的位置是連結、目錄或使用者的檔案 | 結果不受影響，使用者的檔案與連結不變 | `TestWorkingTreeDoesNotAffectMarks`、`TestReceiverIgnoresLinksAtTheMark`、`TestRestoreKeepsAUserFile`、`TestRestoreWhileTheFolderIsMovedAway` |
| 使用者自己提交的檔案或連結占用標記的位置 | 移除不提交也不推送，並說明原因，檔案不變。移走後一起送出。因此不能合併的一台，已取得的標記仍有效 | `TestRemovalWaitsWhenGitHoldsAUserFile`、`TestFetchedMarksCountBeforeTheyAreMerged` |
| 使用者以 `git commit -a` 或 `git add -A` 自行提交 | `git status` 沒有多餘的修改，標記不會被刪除 | `TestMarksSurviveManualCommits` |
| 索引有一行不能同步的備註 | 已同步的條目照樣留下標記，備註不進 Git | `TestUnsyncableTextInTheIndexDoesNotCancelTheMark` |
| 由另一個執行環境負責 Git | 遺忘與復原都說明標記的狀態。改由這個環境負責後補上或移除 | `TestForgetSaysWhenAnotherEnvironmentRunsGit` |
| 遺忘時無法判定同步的範圍（包含 `HEAD` 或分支不見），或另一個程序持有同步鎖 | 照常遺忘。前者說明沒有留下標記，後者不改寫同步的紀錄 | `TestForgetSaysWhenItCannotLeaveAMark`、`TestForgettingDoesNotWriteSyncRecords` |
| 條目有自訂欄位 `"excluded":true`，或標記的內容不完整、不在該位置 | 不是標記，照一般內容處理 | `TestOnlyTheExactMarkExcludes` |
| 改接到另一個記憶庫 | 先前的標記不帶過去，等待移除的也不影響新記憶庫中的標記 | `TestMarksStayInTheirOwnLibrary`、`TestPendingReleaseStaysInItsOwnLibrary` |

## 已知限制：仍可能重匯的情形

下列情形沒有標記的保護，其他環境可能再保存同一份內容。**保存的可以是對話中的 AI，預設不經使用者確認。** 完整的界線見[排除標記](memory-lifecycle.md#排除標記)。

| 情形 | 結果 | 測試 |
|---|---|---|
| 來源是指定文件或原生記憶（以 Claude Code 的格式測試） | 乙機視為另一個項目，列為待分類，沒有索引。以代號排除後，同一份檔案的其他項目照常列出 | `TestForgottenNoteIsOnlyOfferedOnTheOtherDevice` |
| 同上，乙機照匯入的輸出保存，生效的寫入策略為預設（遺忘與徹底刪除） | **直接生效，同步後兩台的日常讀取都再供應。** 待分類清單沒有提到曾被遺忘 | `TestSavingAgainBringsItBack` |
| 同上，乙機生效的寫入策略為 `manual` | 兩台都只有待確認，日常讀取不供應 | 同上 |
| 甲機設了全域的 `manual`，但還沒同步、`sync_content` 為 `memory-only`，或乙機另有本機或專案設定使 `mixed` 生效 | **乙機仍直接生效。** 乙機的 `munin memory-policy` 顯示實際生效的策略與層級 | `TestManualMustBeInEffectWhereItIsSaved` |
| 遺忘的條目是本機限定、所屬專案曾隔離而沒有同步，或所在檔案不能同步 | 條目的正文與原文不進 Git。沒有任何相關內容提交過，或條目是本機限定時，不留標記，乙機列為待分類。後兩種的歷史索引已同步時，仍留下標記 | `TestForgettingLeavesNothingNewInGit` |
| 已同步的條目先移到 `private/`，再遺忘或徹底刪除 | 不留標記，乙機照常匯入。有內容因此從 Git 移除時說明 | `TestForgettingWhatWasMovedToPrivateLeavesNoMark` |
| **乙機離線時已從同一來源保存相同的內容** | **那是另一筆條目，兩台的日常讀取都再供應它，沒有待確認。** 來源不再匯入。遺忘那一筆才停止供應 | `TestTheOtherDevicesOwnEntryStays` |
| 同一台電腦的兩個環境共用一份記憶庫，其中一個遺忘 | 設有遠端時另一個也不匯入。沒有遠端時仍列出、仍提供原文，須另外排除。以兩個家目錄模擬 | `TestEnvironmentsSharingOneLibrary` |
| 使用者以 `--exclude` 排除 | 只在那台有效，不留標記 | `TestOwnExclusionStaysOnThisDevice` |
| 待分類已略過 | 不再列出，索引留著，仍提供原文，仍可排除或遺忘索引 | `TestSkippingIsNotExcluding` |

下列界線沒有專屬的測試：記憶庫換回舊副本後遺忘再復原、遺忘後同步送出前由另一個執行環境接手（曾手動重現：移除送出時沒有標記，執行遺忘的環境再接手後補上），以及兩台都遺忘而其中一台復原時，到另一台再次同步為止的空檔。

這些情形要由使用者處理，命令見[其他設備的同一來源](memory-lifecycle.md#其他設備的同一來源)：

1. 遺忘以前先記下對話識別。
2. 在每個有同一來源、使用各自本機狀態目錄的執行環境排除或遺忘。那裡已自行保存的條目要另外遺忘。
3. 要先確認才保存時，把寫入策略設為 `manual`，完成同步，並在每個環境與適用的專案以 `munin memory-policy` 確認已生效。

## 跨設備時要知道的事

- **復原內容只在執行遺忘的那個環境。** 其他設備，或共用記憶庫的另一個環境，`munin memory-restore` 都列出 0 筆。那個環境遺失或移除本機狀態目錄後，曾經提交的內容可由 Git 歷史自行找回。
- **另一台要同步過才會停止使用。** 執行遺忘的電腦離線、設為手動同步或 `sync_storage=local`，或另一台還沒有取得時，另一台仍提供原本的內容。
- 遺忘與徹底刪除都不改寫 Git 歷史，舊提交仍含原本的內容。
- 另一台離線修改時只改了標題，待確認內容就仍含遺忘的正文，查找時也會列出。確定不要時，請捨棄。
- 另一台的 `import-record.json` 可能仍留有它自己匯入時的對話主題。這份紀錄只在那個環境，有排除標記時查找不會顯示。
- 較早版本的 Munin 不留也不讀排除標記，每一台都要更新才有這項保護。

## 尚未驗證

- 真實的兩台電腦、網路遠端與登入方式、Windows 原生環境，以及 Windows 與 WSL 共用一份記憶庫。
- 真實的對話與匯出檔。來源格式依公開說明合成。
- 真正的斷電與磁碟已滿。儲存中斷以移除寫入權限模擬，推送中斷以強制結束整組程序模擬。
- 兩台設備的時鐘不一致。
- Codex 原生記憶的跨設備重匯，以及由真實 Keeper 或排程觸發的索引重建。
