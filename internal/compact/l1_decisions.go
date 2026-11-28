package compact

import (
	"sort"
	"sync"
)

// L1Decision 是独立于原始消息的冻结记录。Key 是会话内的工具结果位置标识。
// Preview 用 []byte 存储,避免 JSON 对被字节截断的 UTF-8 作替换,改变重放的预览。
type L1Decision struct {
	Key     string `json:"key"`
	Preview []byte `json:"preview,omitempty"`
	Skip    bool   `json:"skip,omitempty"`
}

type replacement struct {
	preview string
	skip    bool
}

// ReplacementState 保存会话级的冻结决策与待持久化决策。并发安全。
type ReplacementState struct {
	mu      sync.Mutex
	dec     map[string]replacement
	pending map[string]struct{}
}

// NewReplacementState 创建决策表。
func NewReplacementState() *ReplacementState { return &ReplacementState{} }

// freeze 添加此前不存在的新决策。调用方须持有 s.mu。
func (s *ReplacementState) freeze(key string, d replacement) {
	if s.dec == nil {
		s.dec = make(map[string]replacement)
	}
	if s.pending == nil {
		s.pending = make(map[string]struct{})
	}
	s.dec[key] = d
	s.pending[key] = struct{}{}
}

func (s *ReplacementState) snapshot() []L1Decision {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pending) == 0 {
		return nil
	}
	delta := make([]L1Decision, 0, len(s.pending))
	for key := range s.pending {
		d := s.dec[key]
		record := L1Decision{Key: key, Skip: d.skip}
		if !d.skip {
			record.Preview = []byte(d.preview)
		}
		delta = append(delta, record)
	}
	sort.Slice(delta, func(i, j int) bool { return delta[i].Key < delta[j].Key })
	return delta
}

func (s *ReplacementState) markPersisted(decisions []L1Decision) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range decisions {
		if frozen, ok := s.dec[d.Key]; ok && frozen == (replacement{preview: string(d.Preview), skip: d.Skip}) {
			delete(s.pending, d.Key)
		}
	}
}

func (s *ReplacementState) restore(decisions []L1Decision) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range decisions {
		// 只能恢复明确的「不替换」或非空替换预览。决策一经冻结不覆盖。
		if d.Key == "" || d.Skip == (len(d.Preview) > 0) {
			continue
		}
		if _, ok := s.dec[d.Key]; ok {
			continue
		}
		if s.dec == nil {
			s.dec = make(map[string]replacement)
		}
		s.dec[d.Key] = replacement{preview: string(d.Preview), skip: d.Skip}
	}
}

// Reset 新会话:清空决策表。
func (s *ReplacementState) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dec, s.pending = nil, nil
}
