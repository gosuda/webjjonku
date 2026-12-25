package app

import "github.com/ironpark/ggui/ui"

// controlStrings returns the words that the controls of ggui add by themselves.
func controlStrings(lang string) ui.Strings {
	if lang != "ko" {
		return ui.DefaultStrings()
	}
	return ui.Strings{
		Close: "닫기", Previous: "이전", Next: "다음", Loading: "불러오는 중",
		DismissFormat: "%s 알림 닫기", AlertContinue: "계속", AlertCancel: "취소",
		SidebarName: "페이지", ToggleSidebar: "페이지 목록 여닫기",
	}
}
