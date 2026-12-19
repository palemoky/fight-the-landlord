package bot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/palemoky/fight-the-landlord/internal/game/card"
	"github.com/palemoky/fight-the-landlord/internal/game/rule"
)

// fakeDouZero 启动一个假的 DouZero 推理服务，返回 respond 给出的动作，并记录收到的请求。
func fakeDouZero(t *testing.T, respond func(req douzeroRequest) douzeroResponse) (*DouZeroEngine, *[]douzeroRequest) {
	t.Helper()

	var requests []douzeroRequest
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/decide_play", r.URL.Path)
		assert.Equal(t, http.MethodPost, r.Method)

		var req douzeroRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req)) {
			return
		}
		requests = append(requests, req)
		_ = json.NewEncoder(w).Encode(respond(req))
	}))
	t.Cleanup(ts.Close)

	return NewDouZeroEngine(ts.URL), &requests
}

func ranksOf(cs []card.Card) []card.Rank {
	ranks := make([]card.Rank, len(cs))
	for i, c := range cs {
		ranks[i] = c.Rank
	}
	return ranks
}

func TestDouZeroRankConversion(t *testing.T) {
	t.Parallel()

	// 3~A 原样对应，2 和大小王是 DouZero 的特殊编码
	special := map[card.Rank]int{card.Rank2: 17, card.RankBlackJoker: 20, card.RankRedJoker: 30}
	for rank := card.Rank3; rank <= card.RankRedJoker; rank++ {
		want, ok := special[rank]
		if !ok {
			want = int(rank)
		}
		assert.Equal(t, want, rankToDouZero(rank), "rank %s", rank)
		assert.Equal(t, rank, douzeroToRank(want), "douzero %d", want)
	}

	assert.Equal(t, []int{30, 20, 17, 14}, cardsToDouZeroInts(cards("R B 2 A")))
	assert.Equal(t, []int{17, 3}, ranksToDouZeroInts([]card.Rank{card.Rank2, card.Rank3}))
}

func TestDouZeroEngine_DecideBid(t *testing.T) {
	t.Parallel()
	e := NewDouZeroEngine("http://unused")

	assert.True(t, e.DecideBid(context.Background(), "bot", cards("R B 2 2 2 2 A K"), nil))
	assert.False(t, e.DecideBid(context.Background(), "bot", cards("3 4 5 6 7 8 9 T"), nil))
}

func TestDouZeroEngine_DecidePlay_UsesServiceAction(t *testing.T) {
	t.Parallel()

	engine, requests := fakeDouZero(t, func(douzeroRequest) douzeroResponse {
		return douzeroResponse{Action: []int{17, 17}} // 一对 2
	})

	gctx := GameContext{
		Hand:        cards("2 2 K 9 5"),
		BottomCards: cards("A K Q"),
		RecentPlays: [2]PlayRecord{play("A A", true), {}},
		CanBeat:     true,
		DouZeroPos:  DouZeroPosLandlordDn,
		PlayedByPos: [3][]card.Rank{{card.RankA, card.RankA}, nil, {card.Rank3}},
		ActionSeq:   [][]card.Rank{{card.Rank3}, nil, {card.RankA, card.RankA}},
		LastMovePos: DouZeroPosLandlord,
	}

	got := engine.DecidePlay(context.Background(), "bot", gctx)
	assert.Equal(t, []card.Rank{card.Rank2, card.Rank2}, ranksOf(got))

	// 请求里带上了完整的局面
	require.Len(t, *requests, 1)
	req := (*requests)[0]
	assert.Equal(t, DouZeroPosLandlordDn, req.Position)
	assert.Equal(t, []int{17, 17, 13, 9, 5}, req.Hand)
	assert.Equal(t, []int{14, 13, 12}, req.BottomCards)
	assert.Equal(t, []int{14, 14}, req.PlayedCardsLandlord)
	assert.Equal(t, []int{3}, req.PlayedCardsLandlordUp)
	assert.Equal(t, [][]int{{3}, {}, {14, 14}}, req.CardPlayActionSeq, "pass 记为空动作")
	assert.Equal(t, []int{14, 14}, req.LastMove)
	assert.Equal(t, DouZeroPosLandlord, req.LastMovePosition)
	assert.False(t, req.MustPlay)
	assert.NotNil(t, req.NumCardsLeft)
}

func TestDouZeroEngine_DecidePlay_LeadSendsNoLastMove(t *testing.T) {
	t.Parallel()

	engine, requests := fakeDouZero(t, func(douzeroRequest) douzeroResponse {
		return douzeroResponse{Action: []int{5}}
	})

	gctx := GameContext{
		Hand:        cards("2 K 9 5"),
		RecentPlays: [2]PlayRecord{play("2", false), {}}, // 自己上一手
		MustPlay:    true,
		DouZeroPos:  DouZeroPosLandlord,
	}

	got := engine.DecidePlay(context.Background(), "bot", gctx)
	assert.Equal(t, []card.Rank{card.Rank5}, ranksOf(got))

	require.Len(t, *requests, 1)
	assert.Empty(t, (*requests)[0].LastMove, "领出时没有要压的牌")
	assert.True(t, (*requests)[0].MustPlay)
}

func TestDouZeroEngine_DecidePlay_PassWithoutCallingService(t *testing.T) {
	t.Parallel()

	engine, requests := fakeDouZero(t, func(douzeroRequest) douzeroResponse {
		return douzeroResponse{Action: []int{3}}
	})

	gctx := GameContext{
		Hand:        cards("3 4 5"),
		RecentPlays: [2]PlayRecord{play("2", true), {}},
		DouZeroPos:  DouZeroPosLandlordUp,
	}

	assert.Nil(t, engine.DecidePlay(context.Background(), "bot", gctx))
	assert.Empty(t, *requests, "压不过时不必问模型")
}

func TestDouZeroEngine_DecidePlay_ServicePass(t *testing.T) {
	t.Parallel()

	engine, _ := fakeDouZero(t, func(douzeroRequest) douzeroResponse {
		return douzeroResponse{Action: []int{}}
	})

	follow := GameContext{
		Hand:        cards("2 K 9"),
		RecentPlays: [2]PlayRecord{play("A", true), {}},
		CanBeat:     true,
		DouZeroPos:  DouZeroPosLandlordUp,
	}
	assert.Nil(t, engine.DecidePlay(context.Background(), "bot", follow), "跟牌时模型说不出就不出")

	// 领出时不允许 pass：改用规则出牌
	lead := GameContext{
		Hand:        cards("2 K 9"),
		RecentPlays: [2]PlayRecord{play("2", false), {}},
		MustPlay:    true,
		DouZeroPos:  DouZeroPosLandlord,
	}
	got := engine.DecidePlay(context.Background(), "bot", lead)
	require.NotNil(t, got, "领出时不能 pass")
	assert.Equal(t, []card.Rank{card.Rank9}, ranksOf(got))
}

// 模型不可用时回退到规则出牌，对局不能因此卡住。
func TestDouZeroEngine_DecidePlay_Fallbacks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		respond func(douzeroRequest) douzeroResponse
	}{
		{"服务返回错误", func(douzeroRequest) douzeroResponse { return douzeroResponse{Error: "model not loaded"} }},
		{"动作里有手上没有的牌", func(douzeroRequest) douzeroResponse { return douzeroResponse{Action: []int{30}} }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			engine, _ := fakeDouZero(t, tt.respond)

			follow := GameContext{
				Hand:        cards("2 K 9"),
				RecentPlays: [2]PlayRecord{play("J", true), {}},
				CanBeat:     true,
				DouZeroPos:  DouZeroPosLandlordUp,
			}
			got := engine.DecidePlay(context.Background(), "bot", follow)
			require.NotNil(t, got)
			parsed, err := rule.ParseHand(got)
			require.NoError(t, err)
			assert.True(t, rule.CanBeat(parsed, follow.RecentPlays[0].Played), "回退出的牌要能压过上家")

			lead := GameContext{
				Hand:        cards("2 K 9"),
				RecentPlays: [2]PlayRecord{play("2", false), {}},
				MustPlay:    true,
				DouZeroPos:  DouZeroPosLandlord,
			}
			require.NotNil(t, engine.DecidePlay(context.Background(), "bot", lead), "领出时回退也不能 pass")
		})
	}
}

func TestDouZeroEngine_DecidePlay_ServiceUnreachable(t *testing.T) {
	t.Parallel()

	ts := httptest.NewServer(http.NotFoundHandler())
	engine := NewDouZeroEngine(ts.URL)
	ts.Close() // 服务不在了

	gctx := GameContext{
		Hand:        cards("2 K 9"),
		RecentPlays: [2]PlayRecord{play("J", true), {}},
		CanBeat:     true,
		DouZeroPos:  DouZeroPosLandlordUp,
	}
	assert.NotNil(t, engine.DecidePlay(context.Background(), "bot", gctx))
}

// 还不知道自己的位置（地主未定）时不调用模型。
func TestDouZeroEngine_DecidePlay_UnknownPosition(t *testing.T) {
	t.Parallel()

	engine, requests := fakeDouZero(t, func(douzeroRequest) douzeroResponse {
		return douzeroResponse{Action: []int{17}}
	})

	gctx := GameContext{Hand: cards("2 K 9"), MustPlay: true}
	got := engine.DecidePlay(context.Background(), "bot", gctx)
	assert.Equal(t, []card.Rank{card.Rank9}, ranksOf(got))
	assert.Empty(t, *requests)
}

func TestDouZeroToCards(t *testing.T) {
	t.Parallel()
	e := NewDouZeroEngine("http://unused")

	hand := []card.Card{
		{Rank: card.RankK, Suit: card.Spade},
		{Rank: card.Rank9, Suit: card.Heart},
		{Rank: card.Rank9, Suit: card.Club},
		{Rank: card.Rank9, Suit: card.Diamond},
		{Rank: card.Rank4, Suit: card.Spade},
	}

	// 三带一：取出的牌来自手牌，各不相同，按点数从小到大
	got := e.douzeroToCards([]int{9, 9, 9, 4}, hand)
	require.Len(t, got, 4)
	assert.Equal(t, []card.Rank{card.Rank4, card.Rank9, card.Rank9, card.Rank9}, ranksOf(got))
	suits := map[card.Suit]bool{}
	for _, c := range got[1:] {
		suits[c.Suit] = true
	}
	assert.Len(t, suits, 3, "三张 9 应是手里三张不同的牌")

	// 手里只有三张 9，要四张拿不出来
	assert.Nil(t, e.douzeroToCards([]int{9, 9, 9, 9}, hand))
}
