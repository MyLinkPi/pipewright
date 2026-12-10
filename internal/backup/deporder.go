// deporder.go:dump 输出次序用的依赖排序(MySQL/PG 的视图套视图共用)。
package backup

// DependencyOrder 按依赖序排列 keys:被依赖者排在依赖它的键之前,互不依赖的键保持入参
// 次序。deps[k] 是 k 直接依赖的名字清单,不在 keys 里的名字忽略(不是本次排序的对象);
// 指向自己的条目同样忽略(目录里的「内部依赖」不是依赖边)。
//
// 出现环(正常目录不会出现;只可能来自文本识别的误判)时,剩余部分按入参次序输出,
// 由服务器在回放时报错——不会死循环,也不会丢对象。
func DependencyOrder(keys []string, deps map[string][]string) []string {
	inSet := make(map[string]bool, len(keys))
	for _, k := range keys {
		inSet[k] = true
	}
	done := make(map[string]bool, len(keys))
	out := make([]string, 0, len(keys))
	for len(out) < len(keys) {
		progress := false
		for _, k := range keys {
			if done[k] {
				continue
			}
			ready := true
			for _, dep := range deps[k] {
				if dep != k && inSet[dep] && !done[dep] {
					ready = false
					break
				}
			}
			if ready {
				out, done[k], progress = append(out, k), true, true
			}
		}
		if !progress {
			for _, k := range keys {
				if !done[k] {
					out, done[k] = append(out, k), true
				}
			}
		}
	}
	return out
}
