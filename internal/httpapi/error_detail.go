package httpapi

import (
	"regexp"
	"strings"
)

// maxErrDetailRunes 限制透传给前端的领域层细节长度,防止异常长输出撑爆响应体。
const maxErrDetailRunes = 400

// urlCredRe 匹配 URL 中的 userinfo(user:pass@),用于细节脱敏。
var urlCredRe = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.\-]*://)[^/@\s]+@`)

// errDetailTail 从包装错误链中剥离领域哨兵前缀,返回具体人话原因。
// 领域层(各 internal/* 包)保证附加尾巴不含凭据明文/密文;此处再做 URL userinfo 脱敏兜底。
func errDetailTail(err error, sentinels ...error) string {
	if err == nil {
		return ""
	}
	s := strings.TrimSpace(err.Error())
	for changed := true; changed; {
		changed = false
		for _, se := range sentinels {
			if se == nil {
				continue
			}
			p := se.Error()
			// 空哨兵文本会让 HasPrefix 恒真且 s 不缩短,必须跳过以防死循环。
			if p == "" || !strings.HasPrefix(s, p) {
				continue
			}
			s = strings.TrimLeft(s[len(p):], ":：- ")
			s = strings.TrimSpace(s)
			changed = true
		}
	}
	if s == "" {
		return ""
	}
	s = urlCredRe.ReplaceAllString(s, "${1}***@")
	r := []rune(s)
	if len(r) > maxErrDetailRunes {
		return string(r[:maxErrDetailRunes]) + "…"
	}
	return s
}

// withErrDetail 在固定人话后追加领域层给出的具体原因(无具体原因则原样返回 msg)。
// 风格与 withAliyunDetail 保持一致,用于替代「凭据无效、无权限或网络不可达」这类猜测式文案。
func withErrDetail(msg string, err error, sentinels ...error) string {
	if d := errDetailTail(err, sentinels...); d != "" {
		return msg + "。具体原因:" + d
	}
	return msg
}
