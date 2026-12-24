package environment

import (
	"errors"

	"milktea-munin/memory"
)

// ReadSettings 回傳這台電腦的清單選擇。Mode 為空字串表示尚未使用環境備份。
func ReadSettings(runtimeRoot string) (s Settings, err error) {
	return s, memory.ReadConfigKey(runtimeRoot, settingsKey, &s)
}

// ChangeSettings 變更清單模式或個別清單，空字串表示沿用。不盤點，也不更新本機基準。
func ChangeSettings(location memory.InitOptions, mode, profile string) error {
	saved, err := ReadSettings(location.RuntimeRoot)
	if err != nil {
		return err
	}
	connected, err := memory.ConnectedDataRoot(location.RuntimeRoot)
	if err != nil {
		return err
	}
	// 有 environment 鍵表示已使用環境備份，不能因調整設定而出現。
	if saved.Mode == "" || connected == "" {
		return errors.New("尚未使用環境備份，請在首次執行 munin-make-a-requirement-backup 時選擇清單模式")
	}
	dataRoot, err := memory.LocateDataRoot(location)
	if err != nil {
		return err
	}
	settings, l, err := chooseLists(dataRoot, saved, mode, profile)
	if err != nil {
		return err
	}
	// 先改本機設定。記憶庫在途中改接時會在這裡停止，這時還沒有改寫可攜需求。
	if err := saveSettings(location.RuntimeRoot, saved, settings); err != nil {
		return err
	}
	for _, d := range []*document{l.common, l.profile} {
		if err := d.save(); err != nil {
			return errors.Join(err, saveSettings(location.RuntimeRoot, settings, saved))
		}
	}
	return nil
}
