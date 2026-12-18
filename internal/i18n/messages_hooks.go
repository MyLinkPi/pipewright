package i18n

func init() {
	register(map[string]map[string]string{
		"Hook 调用记录服务未初始化": {
			"zh-HK": "Hook 調用記錄服務未初始化", "en": "Hook invocation service not initialized",
			"ja": "Hook 呼び出し記録サービスが初期化されていません", "ko": "Hook 호출 기록 서비스가 초기화되지 않았습니다",
			"es": "El servicio de invocaciones Hook no está inicializado", "fr": "Service d'invocations Hook non initialisé",
			"de": "Hook-Aufrufdienst nicht initialisiert",
		},
		"Hook 调用记录不存在": {
			"zh-HK": "Hook 調用記錄不存在", "en": "Hook invocation not found",
			"ja": "Hook 呼び出し記録が見つかりません", "ko": "Hook 호출 기록을 찾을 수 없습니다",
			"es": "Invocación Hook no encontrada", "fr": "Invocation Hook introuvable",
			"de": "Hook-Aufruf nicht gefunden",
		},
	})
}
