package handler

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/palemoky/fight-the-landlord/internal/game/card"
	"github.com/palemoky/fight-the-landlord/internal/game/rule"
	"github.com/palemoky/fight-the-landlord/internal/protocol"
	"github.com/palemoky/fight-the-landlord/internal/protocol/codec"
	"github.com/palemoky/fight-the-landlord/internal/ui/model"
)

const (
	me    = "me"
	alice = "alice"
	bob   = "bob"
)

// newModel 返回一个未连接服务器的客户端模型，身份是 me。
func newModel(t *testing.T) *model.OnlineModel {
	t.Helper()
	m := model.NewOnlineModel("ws://unused.invalid/ws")
	m.SetPlayerInfo(me, "我")
	return m
}

// deliver 让模型处理一条服务器消息。消息先经过编码、解码，和真实收到的一样。
func deliver(t *testing.T, m model.Model, msgType protocol.MessageType, payload any) {
	t.Helper()
	data, err := codec.Encode(codec.MustNewMessage(msgType, payload))
	require.NoError(t, err)
	msg, err := codec.Decode(data)
	require.NoError(t, err)
	require.Equal(t, msgType, msg.Type, "消息类型编码后应保持不变")
	HandleServerMessage(m, msg)
}

func table() []protocol.PlayerInfo {
	return []protocol.PlayerInfo{
		{ID: me, Name: "我", Seat: 0, Online: true},
		{ID: alice, Name: "Alice", Seat: 1, Online: true},
		{ID: bob, Name: "Bob", Seat: 2, Online: true},
	}
}

func infos(ranks ...card.Rank) []protocol.CardInfo {
	out := make([]protocol.CardInfo, len(ranks))
	for i, r := range ranks {
		out[i] = protocol.CardInfo{Suit: int(card.Spade), Rank: int(r)}
	}
	return out
}

func handRanks(cs []card.Card) []card.Rank {
	out := make([]card.Rank, len(cs))
	for i, c := range cs {
		out[i] = c.Rank
	}
	return out
}

func player(t *testing.T, m model.Model, id string) protocol.PlayerInfo {
	t.Helper()
	for _, p := range m.Game().State().Players {
		if p.ID == id {
			return p
		}
	}
	t.Fatalf("玩家 %s 不在列表里", id)
	return protocol.PlayerInfo{}
}

func TestConnected_StoresIdentityAndAsksForStatus(t *testing.T) {
	t.Parallel()
	m := model.NewOnlineModel("ws://unused.invalid/ws")

	deliver(t, m, protocol.MsgConnected, protocol.ConnectedPayload{
		PlayerID: "p1", PlayerName: "机智的柯基", ReconnectToken: "tok",
	})

	assert.Equal(t, "p1", m.PlayerID())
	assert.Equal(t, "机智的柯基", m.PlayerName())
	assert.Equal(t, "tok", m.Client().ReconnectToken)
}

func TestUnknownMessageTypeIsIgnored(t *testing.T) {
	t.Parallel()
	m := newModel(t)
	assert.Nil(t, HandleServerMessage(m, &protocol.Message{Type: "no_such_type"}))
}

func TestRoomLifecycle(t *testing.T) {
	t.Parallel()
	m := newModel(t)
	players := table()

	deliver(t, m, protocol.MsgRoomCreated, protocol.RoomCreatedPayload{RoomCode: "123456", Player: players[0]})
	assert.Equal(t, model.PhaseWaiting, m.Phase())
	assert.Equal(t, "123456", m.Game().State().RoomCode)
	require.Len(t, m.Game().State().Players, 1)

	deliver(t, m, protocol.MsgPlayerJoined, protocol.PlayerJoinedPayload{Player: players[1]})
	deliver(t, m, protocol.MsgPlayerJoined, protocol.PlayerJoinedPayload{Player: players[2]})
	require.Len(t, m.Game().State().Players, 3)

	// 别人准备：只改他的状态，不动自己的输入框
	deliver(t, m, protocol.MsgPlayerReady, protocol.PlayerReadyPayload{PlayerID: alice, Ready: true})
	assert.True(t, player(t, m, alice).Ready)
	assert.Equal(t, "输入 R 准备", m.Input().Placeholder)

	// 自己准备、取消准备
	deliver(t, m, protocol.MsgPlayerReady, protocol.PlayerReadyPayload{PlayerID: me, Ready: true})
	assert.True(t, player(t, m, me).Ready)
	assert.False(t, m.Input().Focused())
	deliver(t, m, protocol.MsgPlayerReady, protocol.PlayerReadyPayload{PlayerID: me, Ready: false})
	assert.False(t, player(t, m, me).Ready)
	assert.True(t, m.Input().Focused())

	// 掉线、上线
	deliver(t, m, protocol.MsgPlayerOffline, protocol.PlayerOfflinePayload{PlayerID: bob})
	assert.False(t, player(t, m, bob).Online)
	deliver(t, m, protocol.MsgPlayerOnline, protocol.PlayerOnlinePayload{PlayerID: bob})
	assert.True(t, player(t, m, bob).Online)

	// 离开
	deliver(t, m, protocol.MsgPlayerLeft, protocol.PlayerLeftPayload{PlayerID: alice})
	require.Len(t, m.Game().State().Players, 2)
	assert.Equal(t, bob, m.Game().State().Players[1].ID)
}

func TestRoomJoined(t *testing.T) {
	t.Parallel()
	m := newModel(t)

	deliver(t, m, protocol.MsgRoomJoined, protocol.RoomJoinedPayload{
		RoomCode: "654321", Player: table()[0], Players: table(),
	})

	assert.Equal(t, model.PhaseWaiting, m.Phase())
	assert.Equal(t, "654321", m.Game().State().RoomCode)
	assert.Len(t, m.Game().State().Players, 3)
}

func TestLobbyData(t *testing.T) {
	t.Parallel()
	m := newModel(t)

	deliver(t, m, protocol.MsgOnlineCount, protocol.OnlineCountPayload{Count: 7})
	assert.Equal(t, 7, m.Lobby().OnlineCount())
	require.NotNil(t, m.GetCurrentNotification())
	assert.Contains(t, m.GetCurrentNotification().Message, "7")

	deliver(t, m, protocol.MsgRoomListResult, protocol.RoomListResultPayload{
		Rooms: []protocol.RoomListItem{{RoomCode: "111111", PlayerCount: 2, MaxPlayers: 3}},
	})
	require.Len(t, m.Lobby().AvailableRooms(), 1)
	assert.Equal(t, "111111", m.Lobby().AvailableRooms()[0].RoomCode)

	deliver(t, m, protocol.MsgStatsResult, protocol.StatsResultPayload{PlayerID: me, TotalGames: 3, Wins: 2})
	require.NotNil(t, m.Lobby().MyStats())
	assert.Equal(t, 2, m.Lobby().MyStats().Wins)

	deliver(t, m, protocol.MsgLeaderboardResult, protocol.LeaderboardResultPayload{
		Type: "total", Entries: []protocol.LeaderboardEntry{{Rank: 1, PlayerID: alice, PlayerName: "Alice", Score: 10}},
	})
	require.Len(t, m.Lobby().Leaderboard(), 1)

	// 空排行榜是“已加载、没有数据”，不是“还没加载”
	deliver(t, m, protocol.MsgLeaderboardResult, protocol.LeaderboardResultPayload{Type: "total"})
	assert.NotNil(t, m.Lobby().Leaderboard())
	assert.Empty(t, m.Lobby().Leaderboard())
}

func TestChatRouting(t *testing.T) {
	t.Parallel()
	m := newModel(t)

	deliver(t, m, protocol.MsgChat, protocol.ChatPayload{SenderName: "Alice", Content: "大厅好", Scope: "lobby"})
	require.Len(t, m.Lobby().ChatHistory(), 1)
	assert.Contains(t, m.Lobby().ChatHistory()[0], "Alice: 大厅好")
	assert.Empty(t, m.Game().ChatHistory())

	deliver(t, m, protocol.MsgChat, protocol.ChatPayload{SenderName: "Bob", Content: "快点", Scope: "room"})
	require.Len(t, m.Game().ChatHistory(), 1)
	assert.Contains(t, m.Game().ChatHistory()[0], "Bob: 快点")

	// 没写范围：不在房间里就进大厅频道，在房间里就进房间频道
	deliver(t, m, protocol.MsgChat, protocol.ChatPayload{Content: "匿名"})
	require.Len(t, m.Lobby().ChatHistory(), 2)
	assert.Contains(t, m.Lobby().ChatHistory()[1], "未知: 匿名")

	m.Game().State().RoomCode = "123456"
	deliver(t, m, protocol.MsgChat, protocol.ChatPayload{Content: "公告", IsSystem: true})
	require.Len(t, m.Game().ChatHistory(), 2)
	assert.Contains(t, m.Game().ChatHistory()[1], "系统: 公告")
}

func TestMaintenanceNotices(t *testing.T) {
	t.Parallel()

	t.Run("服务器主动推送", func(t *testing.T) {
		t.Parallel()
		m := newModel(t)
		deliver(t, m, protocol.MsgMaintenancePush, protocol.MaintenancePayload{Maintenance: true})
		assert.True(t, m.IsMaintenanceMode())
		require.NotNil(t, m.GetCurrentNotification())
		assert.Equal(t, model.NotifyMaintenance, m.GetCurrentNotification().Type)

		deliver(t, m, protocol.MsgMaintenancePush, protocol.MaintenancePayload{Maintenance: false})
		assert.False(t, m.IsMaintenanceMode())
		assert.Nil(t, m.GetCurrentNotification())
	})

	t.Run("客户端查询的回复", func(t *testing.T) {
		t.Parallel()
		m := newModel(t)
		deliver(t, m, protocol.MsgMaintenancePull, protocol.MaintenanceStatusPayload{Maintenance: true})
		assert.True(t, m.IsMaintenanceMode())
	})

	t.Run("带维护错误码的错误消息", func(t *testing.T) {
		t.Parallel()
		m := newModel(t)
		deliver(t, m, protocol.MsgError, protocol.ErrorPayload{Code: protocol.ErrCodeServerMaintenance, Message: "维护中"})
		assert.True(t, m.IsMaintenanceMode())
		require.NotNil(t, m.GetCurrentNotification())
		assert.False(t, m.GetCurrentNotification().Temporary, "维护通知一直显示")
	})
}

func TestErrorDisplay(t *testing.T) {
	t.Parallel()

	// 大厅里：显示为临时通知
	m := newModel(t)
	m.SetPhase(model.PhaseLobby)
	deliver(t, m, protocol.MsgError, protocol.ErrorPayload{Code: protocol.ErrCodeRoomNotFound, Message: "房间不存在"})
	require.NotNil(t, m.GetCurrentNotification())
	assert.Equal(t, model.NotifyError, m.GetCurrentNotification().Type)
	assert.Contains(t, m.GetCurrentNotification().Message, "房间不存在")
	assert.True(t, m.GetCurrentNotification().Temporary)

	// 对局中：显示在输入框里，不打断牌桌
	m = newModel(t)
	m.SetPhase(model.PhasePlaying)
	deliver(t, m, protocol.MsgError, protocol.ErrorPayload{Code: protocol.ErrCodeInvalidCards, Message: "您的牌大不过上家"})
	assert.Equal(t, "您的牌大不过上家", m.Input().Placeholder)
	assert.Nil(t, m.GetCurrentNotification())
}

// 一局从发牌到结算，逐条喂服务器消息，检查界面状态。
func TestGameFlow(t *testing.T) {
	t.Parallel()
	m := newModel(t)
	st := m.Game().State()
	st.IsLandlord = true // 上一局残留的标记

	deliver(t, m, protocol.MsgGameStart, protocol.GameStartPayload{Players: table()})
	assert.Len(t, st.Players, 3)
	assert.False(t, st.IsLandlord, "新一局要清掉上一局的地主标记")

	deliver(t, m, protocol.MsgDealCards, protocol.DealCardsPayload{
		Cards: infos(card.Rank3, card.RankK, card.Rank5, card.Rank5, card.Rank2),
	})
	require.Len(t, st.Hand, 5)
	assert.Equal(t, 17, player(t, m, alice).CardsCount)
	assert.Equal(t, 3, st.CardCounter.GetRemaining()[card.Rank2], "自己手里的牌从记牌器里扣掉")

	// 轮到别人叫地主
	deliver(t, m, protocol.MsgBidTurn, protocol.BidTurnPayload{PlayerID: alice, Timeout: 15, Multiplier: 1})
	assert.Equal(t, model.PhaseBidding, m.Phase())
	assert.Equal(t, alice, m.Game().BidTurn())
	assert.Contains(t, m.Input().Placeholder, "等待 Alice 叫地主")
	assert.False(t, m.Input().Focused())

	deliver(t, m, protocol.MsgBidResult, protocol.BidResultPayload{PlayerID: alice, Bid: true, Multiplier: 1})

	// 轮到自己抢地主
	deliver(t, m, protocol.MsgBidTurn, protocol.BidTurnPayload{PlayerID: me, Timeout: 15, IsGrab: true, Multiplier: 1})
	assert.Equal(t, "抢地主? (Y/N)", m.Input().Placeholder)
	assert.True(t, m.Input().Focused())
	assert.True(t, st.IsGrabTurn)

	deliver(t, m, protocol.MsgBidResult, protocol.BidResultPayload{PlayerID: me, Bid: true, IsGrab: true, Multiplier: 2})
	assert.Equal(t, 2, st.Multiplier)
	deliver(t, m, protocol.MsgBidResult, protocol.BidResultPayload{PlayerID: bob, Bid: false, IsGrab: true, Multiplier: 2})
	deliver(t, m, protocol.MsgBidResult, protocol.BidResultPayload{PlayerID: bob, Bid: false, Multiplier: 2})

	// 自己成为地主
	deliver(t, m, protocol.MsgLandlord, protocol.LandlordPayload{
		PlayerID: me, PlayerName: "我", BottomCards: infos(card.RankA, card.RankA, card.Rank2), Multiplier: 2,
	})
	assert.True(t, st.IsLandlord)
	assert.True(t, player(t, m, me).IsLandlord)
	assert.False(t, player(t, m, alice).IsLandlord)
	assert.Equal(t, 20, player(t, m, me).CardsCount)
	assert.Len(t, st.BottomCards, 3)
	assert.False(t, st.IsGrabTurn)
	assert.Equal(t, 2, st.CardCounter.GetRemaining()[card.Rank2], "地主拿到的底牌也从记牌器里扣掉")

	// 地主领出
	deliver(t, m, protocol.MsgPlayTurn, protocol.PlayTurnPayload{PlayerID: me, Timeout: 30, MustPlay: true})
	assert.Equal(t, model.PhasePlaying, m.Phase())
	assert.Equal(t, me, st.CurrentTurn)
	assert.Contains(t, m.Input().Placeholder, "必须出牌")
	assert.True(t, m.Input().Focused())

	deliver(t, m, protocol.MsgCardPlayed, protocol.CardPlayedPayload{
		PlayerID: me, PlayerName: "我", Cards: infos(card.Rank5, card.Rank5), CardsLeft: 3, HandType: rule.Pair.String(),
	})
	assert.Equal(t, []card.Rank{card.Rank2, card.RankK, card.Rank3}, handRanks(st.Hand), "打出的牌从手牌里移除")
	assert.Equal(t, me, st.LastPlayedBy)
	assert.Equal(t, 3, player(t, m, me).CardsCount)
	assert.Equal(t, 2, st.CardCounter.GetRemaining()[card.Rank5], "自己出的牌发牌时已经扣过，不再重复扣")

	// 别人跟牌
	deliver(t, m, protocol.MsgPlayTurn, protocol.PlayTurnPayload{PlayerID: alice, Timeout: 30})
	assert.Contains(t, m.Input().Placeholder, "等待 Alice 出牌")
	assert.False(t, m.Input().Focused())

	deliver(t, m, protocol.MsgCardPlayed, protocol.CardPlayedPayload{
		PlayerID: alice, PlayerName: "Alice", Cards: infos(card.Rank9, card.Rank9), CardsLeft: 15, HandType: rule.Pair.String(),
	})
	assert.Equal(t, "Alice", st.LastPlayedName)
	assert.Equal(t, 15, player(t, m, alice).CardsCount)
	assert.Equal(t, 2, st.CardCounter.GetRemaining()[card.Rank9], "别人出的牌从记牌器里扣掉")

	// 炸弹翻倍
	deliver(t, m, protocol.MsgCardPlayed, protocol.CardPlayedPayload{
		PlayerID: bob, PlayerName: "Bob", Cards: infos(card.Rank7, card.Rank7, card.Rank7, card.Rank7),
		CardsLeft: 13, HandType: rule.Bomb.String(),
	})
	assert.Equal(t, 4, st.Multiplier)

	// 轮到自己：压不过 / 压得过
	deliver(t, m, protocol.MsgPlayTurn, protocol.PlayTurnPayload{PlayerID: me, Timeout: 30})
	assert.Contains(t, m.Input().Placeholder, "没有能大过上家的牌")
	deliver(t, m, protocol.MsgPlayTurn, protocol.PlayTurnPayload{PlayerID: me, Timeout: 30, CanBeat: true})
	assert.Equal(t, "出牌或 PASS", m.Input().Placeholder)

	deliver(t, m, protocol.MsgPlayerPass, protocol.PlayerPassPayload{PlayerID: me, PlayerName: "我"})

	// 结算：数据先存好，画面稍后才切换
	cmd := HandleServerMessage(m, codec.MustNewMessage(protocol.MsgGameOver, protocol.GameOverPayload{
		WinnerID: bob, WinnerName: "Bob", IsLandlord: false, Multiplier: 4,
		Scores: []protocol.PlayerScore{{PlayerID: me, Score: -8}},
	}))
	assert.NotNil(t, cmd, "结算页延迟切换")
	assert.Equal(t, "Bob", st.Winner)
	assert.False(t, st.WinnerIsLandlord)
	assert.Equal(t, 4, st.FinalMultiplier)
	assert.Len(t, st.Scores, 1)
	assert.Equal(t, model.PhasePlaying, m.Phase(), "先停在牌桌上展示最后一手牌")
}

// 各种牌型的出牌消息都能处理（报牌语音按牌型分支）。
func TestCardPlayed_EveryHandType(t *testing.T) {
	t.Parallel()

	types := []rule.HandType{
		rule.Single, rule.Pair, rule.Trio, rule.TrioWithSingle, rule.TrioWithPair, rule.Straight,
		rule.PairStraight, rule.Plane, rule.PlaneWithSingles, rule.PlaneWithPairs, rule.Bomb,
		rule.FourWithTwo, rule.FourWithTwoPairs, rule.Rocket,
	}
	for _, ht := range types {
		m := newModel(t)
		m.Game().State().Players = table()
		for i := range m.Game().State().Players {
			m.Game().State().Players[i].CardsCount = 17
		}

		// 领出，再由另一家压过
		for _, who := range []string{alice, bob} {
			deliver(t, m, protocol.MsgCardPlayed, protocol.CardPlayedPayload{
				PlayerID: who, Cards: infos(card.RankBlackJoker, card.RankRedJoker), CardsLeft: 2, HandType: ht.String(),
			})
		}
		assert.Equal(t, bob, m.Game().State().LastPlayedBy, ht.String())
		assert.Equal(t, ht.String(), m.Game().State().LastHandType)
	}
}

func TestRankToken(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "joker_small", rankToken([]card.Card{{Rank: card.RankBlackJoker}}))
	assert.Equal(t, "joker_big", rankToken([]card.Card{{Rank: card.RankRedJoker}}))
	// 三带一报的是三张的点数
	trio := []card.Card{{Rank: card.Rank4}, {Rank: card.Rank9}, {Rank: card.Rank9}, {Rank: card.Rank9}}
	assert.Equal(t, card.Rank9, modeRank(trio))
	assert.Equal(t, card.Rank9.String(), rankToken(trio))
}

func TestReconnected(t *testing.T) {
	t.Parallel()

	t.Run("不在房间里回到大厅", func(t *testing.T) {
		t.Parallel()
		m := newModel(t)
		m.SetMaintenanceMode(true)
		m.SetNotification(model.NotifyMaintenance, "维护中", false)

		deliver(t, m, protocol.MsgReconnected, protocol.ReconnectedPayload{PlayerID: me, PlayerName: "我"})

		assert.Equal(t, model.PhaseLobby, m.Phase())
		assert.False(t, m.IsMaintenanceMode(), "掉线前的维护状态已过期，等服务器重新告知")
	})

	t.Run("在房间里但还没开局", func(t *testing.T) {
		t.Parallel()
		m := newModel(t)
		deliver(t, m, protocol.MsgReconnected, protocol.ReconnectedPayload{PlayerID: me, PlayerName: "我", RoomCode: "123456"})

		assert.Equal(t, model.PhaseWaiting, m.Phase())
		assert.Equal(t, "123456", m.Game().State().RoomCode)
	})

	t.Run("叫地主阶段不泄露底牌", func(t *testing.T) {
		t.Parallel()
		m := newModel(t)
		deliver(t, m, protocol.MsgReconnected, protocol.ReconnectedPayload{
			PlayerID: me, PlayerName: "我", RoomCode: "123456",
			GameState: &protocol.GameStateDTO{
				Phase: "bidding", Players: table(),
				Hand:        infos(card.Rank3, card.Rank4),
				BottomCards: infos(card.RankA, card.RankA, card.Rank2),
				CurrentTurn: alice,
			},
		})

		assert.Equal(t, model.PhaseBidding, m.Phase())
		assert.Empty(t, m.Game().State().BottomCards)
		assert.Len(t, m.Game().State().Hand, 2)
	})

	t.Run("出牌阶段用服务器快照覆盖本地状态", func(t *testing.T) {
		t.Parallel()
		m := newModel(t)
		st := m.Game().State()
		// 掉线前的过期状态
		st.LastPlayedName = "过期"
		st.Hand = []card.Card{{Rank: card.Rank3}}

		players := table()
		players[0].IsLandlord = true
		players[0].CardsCount = 3
		players[1].CardsCount = 9

		deliver(t, m, protocol.MsgReconnected, protocol.ReconnectedPayload{
			PlayerID: me, PlayerName: "我", RoomCode: "123456",
			GameState: &protocol.GameStateDTO{
				Phase: "playing", Players: players,
				Hand:        infos(card.Rank4, card.RankK, card.Rank2),
				BottomCards: infos(card.RankA, card.RankA, card.Rank6),
				CurrentTurn: me, LastPlayed: infos(card.RankQ, card.RankQ), LastPlayerID: alice,
				MustPlay: false, CanBeat: true,
			},
		})

		assert.Equal(t, model.PhasePlaying, m.Phase())
		assert.Equal(t, []card.Rank{card.Rank2, card.RankK, card.Rank4}, handRanks(st.Hand))
		assert.True(t, st.IsLandlord)
		assert.Len(t, st.BottomCards, 3)
		assert.Equal(t, me, st.CurrentTurn)
		assert.Equal(t, "Alice", st.LastPlayedName)
		assert.Equal(t, rule.Pair.String(), st.LastHandType)
		assert.Equal(t, 9, player(t, m, alice).CardsCount)

		// 记牌器按能看到的牌重建：手牌、底牌、上家出的牌
		remaining := st.CardCounter.GetRemaining()
		assert.Equal(t, 3, remaining[card.Rank2])
		assert.Equal(t, 2, remaining[card.RankA])
		assert.Equal(t, 2, remaining[card.RankQ])
	})
}
