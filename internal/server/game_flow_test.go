package server

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/palemoky/fight-the-landlord/internal/config"
	"github.com/palemoky/fight-the-landlord/internal/protocol"
	"github.com/palemoky/fight-the-landlord/internal/protocol/codec"
	"github.com/palemoky/fight-the-landlord/internal/transport"
)

// scriptedPlayer 是按固定策略自动打牌的测试玩家：
// 领出时出最小的一张单牌，跟牌时一律不出。这样地主会连续领出、一张张把牌出完。
type scriptedPlayer struct {
	conn    *websocket.Conn
	id      string
	name    string
	wantBid bool

	hand []protocol.CardInfo

	// 观察到的其他玩家的出牌 / 不出次数
	othersActed int
	// 观察到足够多其他玩家的动作后提前结束（0 表示打到终局）
	stopAfterOthersActed int
}

type gameResult struct {
	player *scriptedPlayer
	over   *protocol.GameOverPayload
	err    error
}

func (p *scriptedPlayer) write(msgType protocol.MessageType, payload any) error {
	data, err := codec.Encode(codec.MustNewMessage(msgType, payload))
	if err != nil {
		return err
	}
	return p.conn.WriteMessage(websocket.BinaryMessage, data)
}

// run 读取消息并按策略应对，直到对局结束。在独立 goroutine 中运行，不直接调用 t。
func (p *scriptedPlayer) run(deadline time.Duration) gameResult {
	_ = p.conn.SetReadDeadline(time.Now().Add(deadline))
	for {
		_, data, err := p.conn.ReadMessage()
		if err != nil {
			return gameResult{player: p, err: fmt.Errorf("%s 读取失败: %w", p.name, err)}
		}
		msg, err := codec.Decode(data)
		if err != nil {
			return gameResult{player: p, err: err}
		}

		over, err := p.react(msg)
		if err != nil || over != nil {
			return gameResult{player: p, over: over, err: err}
		}
		if p.stopAfterOthersActed > 0 && p.othersActed >= p.stopAfterOthersActed {
			return gameResult{player: p}
		}
	}
}

func (p *scriptedPlayer) react(msg *protocol.Message) (*protocol.GameOverPayload, error) {
	switch msg.Type {
	case protocol.MsgDealCards:
		deal, err := codec.ParsePayload[protocol.DealCardsPayload](msg)
		if err != nil {
			return nil, err
		}
		p.hand = deal.Cards

	case protocol.MsgBidTurn:
		turn, err := codec.ParsePayload[protocol.BidTurnPayload](msg)
		if err != nil {
			return nil, err
		}
		if turn.PlayerID == p.id {
			return nil, p.write(protocol.MsgBid, protocol.BidPayload{Bid: p.wantBid})
		}

	case protocol.MsgPlayTurn:
		turn, err := codec.ParsePayload[protocol.PlayTurnPayload](msg)
		if err != nil {
			return nil, err
		}
		if turn.PlayerID != p.id {
			return nil, nil
		}
		if !turn.MustPlay {
			return nil, p.write(protocol.MsgPass, nil)
		}
		if len(p.hand) == 0 {
			return nil, errors.New(p.name + " 轮到出牌但手里没牌")
		}
		smallest := slices.MinFunc(p.hand, func(a, b protocol.CardInfo) int { return a.Rank - b.Rank })
		return nil, p.write(protocol.MsgPlayCards, protocol.PlayCardsPayload{Cards: []protocol.CardInfo{smallest}})

	case protocol.MsgCardPlayed:
		played, err := codec.ParsePayload[protocol.CardPlayedPayload](msg)
		if err != nil {
			return nil, err
		}
		if played.PlayerID != p.id {
			p.othersActed++
			return nil, nil
		}
		for _, c := range played.Cards {
			if i := slices.Index(p.hand, c); i >= 0 {
				p.hand = slices.Delete(p.hand, i, i+1)
			}
		}

	case protocol.MsgPlayerPass:
		pass, err := codec.ParsePayload[protocol.PlayerPassPayload](msg)
		if err != nil {
			return nil, err
		}
		if pass.PlayerID != p.id {
			p.othersActed++
		}

	case protocol.MsgGameOver:
		return codec.ParsePayload[protocol.GameOverPayload](msg)
	}
	return nil, nil
}

func newScriptedPlayer(t *testing.T, wsURL string, wantBid bool) *scriptedPlayer {
	t.Helper()
	conn, connected := dial(t, wsURL)
	return &scriptedPlayer{conn: conn, id: connected.PlayerID, name: connected.PlayerName, wantBid: wantBid}
}

// 三个真人通过快速匹配凑成一桌，从叫地主一直打到终局，再查战绩和排行榜。
func TestQuickMatch_FullGame(t *testing.T) {
	t.Parallel()

	srv, wsURL := newTestServer(t, nil)

	// 只有第一个玩家叫地主，所以他一定是地主
	players := []*scriptedPlayer{
		newScriptedPlayer(t, wsURL, true),
		newScriptedPlayer(t, wsURL, false),
		newScriptedPlayer(t, wsURL, false),
	}
	landlord := players[0]

	for _, p := range players {
		require.NoError(t, p.write(protocol.MsgQuickMatch, nil))
	}

	results := make(chan gameResult, len(players))
	for _, p := range players {
		go func() { results <- p.run(30 * time.Second) }()
	}

	for range players {
		res := <-results
		require.NoError(t, res.err)
		require.NotNil(t, res.over)

		// 地主一张张出完 20 张牌获胜，两个农民一张没出
		assert.Equal(t, landlord.id, res.over.WinnerID)
		assert.True(t, res.over.IsLandlord)
		assert.Positive(t, res.over.Multiplier)
		require.Len(t, res.over.PlayerHands, 3)
		require.Len(t, res.over.Scores, 3)
	}
	assert.Empty(t, landlord.hand)
	assert.Len(t, players[1].hand, 17)

	// 战绩写入后可以查到：地主 1 胜
	var stats *protocol.StatsResultPayload
	require.Eventually(t, func() bool {
		send(t, landlord.conn, protocol.MsgGetStats, nil)
		var err error
		stats, err = codec.ParsePayload[protocol.StatsResultPayload](readUntil(t, landlord.conn, protocol.MsgStatsResult))
		return err == nil && stats.TotalGames == 1
	}, 5*time.Second, 50*time.Millisecond)
	assert.Equal(t, 1, stats.Wins)
	assert.Equal(t, 1, stats.LandlordGames)
	assert.Equal(t, 1, stats.LandlordWins)
	assert.Equal(t, landlord.id, stats.PlayerID)

	// 农民 1 负
	farmer := players[1]
	send(t, farmer.conn, protocol.MsgGetStats, nil)
	farmerStats, err := codec.ParsePayload[protocol.StatsResultPayload](readUntil(t, farmer.conn, protocol.MsgStatsResult))
	require.NoError(t, err)
	assert.Equal(t, 1, farmerStats.TotalGames)
	assert.Equal(t, 1, farmerStats.Losses)

	// 排行榜里有这三个人
	send(t, farmer.conn, protocol.MsgGetLeaderboard, protocol.GetLeaderboardPayload{Type: "total", Limit: 10})
	board, err := codec.ParsePayload[protocol.LeaderboardResultPayload](readUntil(t, farmer.conn, protocol.MsgLeaderboardResult))
	require.NoError(t, err)
	assert.Len(t, board.Entries, 3)

	// 对局结束后没有进行中的游戏
	require.Eventually(t, func() bool { return srv.roomManager.GetActiveGamesCount() == 0 },
		5*time.Second, 50*time.Millisecond)
}

// 人机练习：一个真人加两个机器人开局，机器人会自己叫地主、出牌。
func TestPracticeMatch_BotsPlay(t *testing.T) {
	t.Parallel()

	srv, wsURL := newTestServer(t, func(cfg *config.Config) {
		cfg.BOT.Enabled = true
		cfg.BOT.DouZeroEnabled = false
	})

	human := newScriptedPlayer(t, wsURL, true)
	human.stopAfterOthersActed = 4
	require.NoError(t, human.write(protocol.MsgPracticeMatch, nil))

	res := human.run(45 * time.Second)
	require.NoError(t, res.err)
	assert.GreaterOrEqual(t, human.othersActed, 4, "机器人应当在自己的回合出牌或不出")

	// 房间里是 1 个真人 + 2 个机器人
	room := srv.roomManager.GetRoomByPlayerID(human.id)
	require.NotNil(t, room)
	_, all := room.PlayerInfoSnapshot(human.id)
	require.Len(t, all, 3)
	bots := 0
	for _, p := range all {
		if p.IsBot {
			bots++
		}
	}
	assert.Equal(t, 2, bots)
}

// 大厅和房间里的各种查询、聊天、准备与离开。
func TestLobbyAndRoomRequests(t *testing.T) {
	t.Parallel()

	srv, wsURL := newTestServer(t, nil)

	connA, a := dial(t, wsURL)
	connB, b := dial(t, wsURL)

	// 心跳
	send(t, connA, protocol.MsgPing, protocol.PingPayload{Timestamp: 4242})
	pong, err := codec.ParsePayload[protocol.PongPayload](readUntil(t, connA, protocol.MsgPong))
	require.NoError(t, err)
	assert.Equal(t, int64(4242), pong.ClientTimestamp)
	assert.Positive(t, pong.ServerTimestamp)

	// 在线人数
	send(t, connA, protocol.MsgGetOnlineCount, nil)
	count, err := codec.ParsePayload[protocol.OnlineCountPayload](readUntil(t, connA, protocol.MsgOnlineCount))
	require.NoError(t, err)
	assert.Equal(t, 2, count.Count)

	// 维护状态
	send(t, connA, protocol.MsgGetMaintenanceStatus, nil)
	maint, err := codec.ParsePayload[protocol.MaintenanceStatusPayload](readUntil(t, connA, protocol.MsgMaintenancePull))
	require.NoError(t, err)
	assert.False(t, maint.Maintenance)

	// 大厅聊天：另一个大厅玩家能收到，带服务端填的发送者信息
	send(t, connA, protocol.MsgChat, protocol.ChatPayload{Content: "大家好", Scope: "lobby"})
	chat := readMatching(t, connB, protocol.MsgChat, func(c *protocol.ChatPayload) bool { return c.Content == "大家好" })
	assert.Equal(t, a.PlayerID, chat.SenderID)
	assert.Equal(t, a.PlayerName, chat.SenderName)

	// 没有战绩时也能查
	send(t, connA, protocol.MsgGetStats, nil)
	stats, err := codec.ParsePayload[protocol.StatsResultPayload](readUntil(t, connA, protocol.MsgStatsResult))
	require.NoError(t, err)
	assert.Zero(t, stats.TotalGames)

	// 建房后出现在房间列表里
	send(t, connA, protocol.MsgCreateRoom, nil)
	created, err := codec.ParsePayload[protocol.RoomCreatedPayload](readUntil(t, connA, protocol.MsgRoomCreated))
	require.NoError(t, err)
	assert.Equal(t, a.PlayerID, created.Player.ID)

	send(t, connB, protocol.MsgGetRoomList, nil)
	list, err := codec.ParsePayload[protocol.RoomListResultPayload](readUntil(t, connB, protocol.MsgRoomListResult))
	require.NoError(t, err)
	require.Len(t, list.Rooms, 1)
	assert.Equal(t, created.RoomCode, list.Rooms[0].RoomCode)
	assert.Equal(t, 1, list.Rooms[0].PlayerCount)

	// 加入不存在的房间报错
	send(t, connB, protocol.MsgJoinRoom, protocol.JoinRoomPayload{RoomCode: "000000"})
	readUntil(t, connB, protocol.MsgError)

	// 加入房间：房主收到通知，加入者拿到两人的信息
	send(t, connB, protocol.MsgJoinRoom, protocol.JoinRoomPayload{RoomCode: created.RoomCode})
	joined, err := codec.ParsePayload[protocol.RoomJoinedPayload](readUntil(t, connB, protocol.MsgRoomJoined))
	require.NoError(t, err)
	assert.Equal(t, b.PlayerID, joined.Player.ID)
	assert.Len(t, joined.Players, 2)
	readUntil(t, connA, protocol.MsgPlayerJoined)

	// 准备与取消准备会广播给房间
	send(t, connB, protocol.MsgReady, nil)
	ready := readMatching(t, connA, protocol.MsgPlayerReady, func(*protocol.PlayerReadyPayload) bool { return true })
	assert.Equal(t, b.PlayerID, ready.PlayerID)
	assert.True(t, ready.Ready)

	send(t, connB, protocol.MsgCancelReady, nil)
	ready = readMatching(t, connA, protocol.MsgPlayerReady, func(*protocol.PlayerReadyPayload) bool { return true })
	assert.False(t, ready.Ready)

	// 还没开局时叫地主、出牌、不出都会被拒绝
	for _, msgType := range []protocol.MessageType{protocol.MsgBid, protocol.MsgPlayCards, protocol.MsgPass} {
		var payload any
		switch msgType {
		case protocol.MsgBid:
			payload = protocol.BidPayload{Bid: true}
		case protocol.MsgPlayCards:
			payload = protocol.PlayCardsPayload{Cards: []protocol.CardInfo{{Rank: 3}}}
		}
		send(t, connB, msgType, payload)
		readUntil(t, connB, protocol.MsgError)
	}

	// 离开房间：房主收到通知，房间里只剩一人
	send(t, connB, protocol.MsgLeaveRoom, nil)
	readUntil(t, connA, protocol.MsgPlayerLeft)
	require.Eventually(t, func() bool {
		c := srv.GetClientByID(b.PlayerID)
		return c != nil && c.GetRoom() == ""
	}, 5*time.Second, 10*time.Millisecond)
	room := srv.roomManager.GetRoom(created.RoomCode)
	require.NotNil(t, room)
	_, all := room.PlayerInfoSnapshot(a.PlayerID)
	assert.Len(t, all, 1)

	// 房主也离开后房间解散
	send(t, connA, protocol.MsgLeaveRoom, nil)
	require.Eventually(t, func() bool { return srv.roomManager.GetRoom(created.RoomCode) == nil },
		5*time.Second, 10*time.Millisecond)
}

// 维护模式：拒绝新连接，大厅玩家收到通知，建房和匹配被拒。
func TestMaintenanceMode(t *testing.T) {
	t.Parallel()

	srv, wsURL := newTestServer(t, nil)
	conn, _ := dial(t, wsURL)

	srv.EnterMaintenanceMode()
	assert.True(t, srv.IsMaintenanceMode())

	notice, err := codec.ParsePayload[protocol.ErrorPayload](readUntil(t, conn, protocol.MsgError))
	require.NoError(t, err)
	assert.Equal(t, protocol.ErrCodeServerMaintenance, notice.Code)

	send(t, conn, protocol.MsgGetMaintenanceStatus, nil)
	maint, err := codec.ParsePayload[protocol.MaintenanceStatusPayload](readUntil(t, conn, protocol.MsgMaintenancePull))
	require.NoError(t, err)
	assert.True(t, maint.Maintenance)

	for _, msgType := range []protocol.MessageType{protocol.MsgCreateRoom, protocol.MsgQuickMatch, protocol.MsgPracticeMatch} {
		send(t, conn, msgType, nil)
		rejected, err := codec.ParsePayload[protocol.ErrorPayload](readUntil(t, conn, protocol.MsgError))
		require.NoError(t, err)
		assert.Equal(t, protocol.ErrCodeServerMaintenance, rejected.Code, "%s 在维护模式下应被拒绝", msgType)
	}

	_, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	require.Error(t, err)
	require.NotNil(t, resp)
	_ = resp.Body.Close()
	assert.Equal(t, 503, resp.StatusCode)
}

// 真实客户端的传输层：连接断开后自动重连，并且重连回来的仍是原来的玩家。
func TestTransportClient_ReconnectsAsSamePlayer(t *testing.T) {
	t.Parallel()

	srv, wsURL := newTestServer(t, nil)

	client := transport.NewClient(wsURL)
	reconnected := make(chan struct{}, 1)
	client.OnReconnect = func() {
		select {
		case reconnected <- struct{}{}:
		default:
		}
	}
	require.NoError(t, client.Connect())
	t.Cleanup(client.Close)

	// 等握手完成，拿到身份
	require.Eventually(t, func() bool { return srv.GetOnlineCount() == 1 }, 5*time.Second, 10*time.Millisecond)
	var original string
	require.Eventually(t, func() bool {
		srv.clientsMu.RLock()
		defer srv.clientsMu.RUnlock()
		for id := range srv.clients {
			original = id
		}
		return original != "" && srv.sessionManager.GetSession(original) != nil
	}, 5*time.Second, 10*time.Millisecond)
	time.Sleep(200 * time.Millisecond) // 让客户端处理完握手消息

	// 服务端掐断连接
	srv.GetClientByID(original).Close()

	select {
	case <-reconnected:
	case <-time.After(15 * time.Second):
		t.Fatal("客户端没有在预期时间内重连成功")
	}

	// 重连后服务端只有这一个玩家，而且还是原来的 ID
	require.Eventually(t, func() bool { return srv.GetOnlineCount() == 1 }, 5*time.Second, 10*time.Millisecond)
	require.NotNil(t, srv.GetClientByID(original), "重连后应沿用原来的玩家身份")
	assert.True(t, srv.sessionManager.IsOnline(original))
	assert.False(t, client.IsReconnecting())
}
