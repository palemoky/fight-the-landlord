package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/palemoky/fight-the-landlord/internal/config"
	"github.com/palemoky/fight-the-landlord/internal/protocol"
	"github.com/palemoky/fight-the-landlord/internal/protocol/codec"
)

// newTestServer 启动一个带真实 WebSocket 端点的服务器，返回服务器和 ws:// 地址。
func newTestServer(t *testing.T, mutate func(*config.Config)) (srv *Server, wsURL string) {
	t.Helper()

	mr := miniredis.RunT(t)

	cfg := config.Default()
	cfg.Redis.Addr = mr.Addr()
	cfg.Redis.Password = ""
	cfg.BOT.Enabled = false
	// 测试里所有连接都来自 127.0.0.1，放宽按 IP 的连接限流
	cfg.Security.RateLimit.MaxPerSecond = 1000
	cfg.Security.RateLimit.MaxPerMinute = 1000
	// 测试里的脚本玩家瞬间应答，一秒内的消息数远超真人
	cfg.Security.MessageLimit.MaxPerSecond = 10000
	if mutate != nil {
		mutate(cfg)
	}

	srv, err := NewServer(cfg)
	require.NoError(t, err)

	ts := httptest.NewServer(http.HandlerFunc(srv.handleWebSocket))
	t.Cleanup(ts.Close)

	return srv, "ws" + strings.TrimPrefix(ts.URL, "http")
}

// dial 建立连接并返回握手后服务端下发的身份信息。
func dial(t *testing.T, wsURL string) (*websocket.Conn, *protocol.ConnectedPayload) {
	t.Helper()

	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	require.NoError(t, err)
	_ = resp.Body.Close()
	t.Cleanup(func() { _ = conn.Close() })

	connected, err := codec.ParsePayload[protocol.ConnectedPayload](readUntil(t, conn, protocol.MsgConnected))
	require.NoError(t, err)
	return conn, connected
}

func send(t *testing.T, conn *websocket.Conn, msgType protocol.MessageType, payload any) {
	t.Helper()

	data, err := codec.Encode(codec.MustNewMessage(msgType, payload))
	require.NoError(t, err)
	require.NoError(t, conn.WriteMessage(websocket.BinaryMessage, data))
}

// readUntil 读取消息直到遇到指定类型，其间的其他消息丢弃。
func readUntil(t *testing.T, conn *websocket.Conn, want protocol.MessageType) *protocol.Message {
	t.Helper()

	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	for {
		_, data, err := conn.ReadMessage()
		require.NoError(t, err, "等待 %s 消息", want)

		msg, err := codec.Decode(data)
		require.NoError(t, err)
		if msg.Type == want {
			return msg
		}
	}
}

func TestHandleWebSocket_MaxConnectionsHeldUntilDisconnect(t *testing.T) {
	t.Parallel()

	srv, wsURL := newTestServer(t, func(cfg *config.Config) {
		cfg.Server.MaxConnections = 1
	})

	first, _ := dial(t, wsURL)
	assert.Len(t, srv.semaphore, 1, "连接存续期间应一直占用名额")

	// 名额已满：第二条连接在握手阶段被拒绝
	_, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	require.Error(t, err)
	require.NotNil(t, resp)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)

	// 第一条连接断开后名额归还
	require.NoError(t, first.Close())
	require.Eventually(t, func() bool { return len(srv.semaphore) == 0 },
		5*time.Second, 10*time.Millisecond)

	dial(t, wsURL)
	assert.Len(t, srv.semaphore, 1)
}

func TestHandleWebSocket_DisconnectReleasesPerClientState(t *testing.T) {
	t.Parallel()

	srv, wsURL := newTestServer(t, nil)

	conn, connected := dial(t, wsURL)

	// 发一条消息，让消息限流器为该客户端建立记录
	send(t, conn, protocol.MsgGetOnlineCount, nil)
	readUntil(t, conn, protocol.MsgOnlineCount)

	srv.messageLimiter.mu.RLock()
	_, tracked := srv.messageLimiter.limits[connected.PlayerID]
	srv.messageLimiter.mu.RUnlock()
	require.True(t, tracked)

	require.NoError(t, conn.Close())

	require.Eventually(t, func() bool {
		srv.messageLimiter.mu.RLock()
		defer srv.messageLimiter.mu.RUnlock()
		_, ok := srv.messageLimiter.limits[connected.PlayerID]
		return !ok
	}, 5*time.Second, 10*time.Millisecond, "断开后应清除限流记录")

	assert.Nil(t, srv.GetClientByID(connected.PlayerID))
	assert.False(t, srv.sessionManager.IsOnline(connected.PlayerID))
}

func TestReconnect_RestoresIdentityAndRoom(t *testing.T) {
	t.Parallel()

	srv, wsURL := newTestServer(t, nil)

	// A 建房，B 加入（留一个人在线，房间才不会因全员掉线被清理）
	connA, a := dial(t, wsURL)
	send(t, connA, protocol.MsgCreateRoom, nil)
	created, err := codec.ParsePayload[protocol.RoomCreatedPayload](readUntil(t, connA, protocol.MsgRoomCreated))
	require.NoError(t, err)

	connB, _ := dial(t, wsURL)
	send(t, connB, protocol.MsgJoinRoom, protocol.JoinRoomPayload{RoomCode: created.RoomCode})
	readUntil(t, connB, protocol.MsgRoomJoined)

	// A 掉线
	require.NoError(t, connA.Close())
	readUntil(t, connB, protocol.MsgPlayerOffline)
	require.False(t, srv.sessionManager.IsOnline(a.PlayerID))

	// A 用新连接重连
	connA2, temp := dial(t, wsURL)
	require.NotEqual(t, a.PlayerID, temp.PlayerID)
	send(t, connA2, protocol.MsgReconnect, protocol.ReconnectPayload{
		Token:    a.ReconnectToken,
		PlayerID: a.PlayerID,
	})

	reconnected, err := codec.ParsePayload[protocol.ReconnectedPayload](readUntil(t, connA2, protocol.MsgReconnected))
	require.NoError(t, err)
	assert.Equal(t, a.PlayerID, reconnected.PlayerID)
	assert.Equal(t, a.PlayerName, reconnected.PlayerName)
	assert.Equal(t, created.RoomCode, reconnected.RoomCode)

	// B 收到的上线通知带的是 A 原来的身份
	online, err := codec.ParsePayload[protocol.PlayerOnlinePayload](readUntil(t, connB, protocol.MsgPlayerOnline))
	require.NoError(t, err)
	assert.Equal(t, a.PlayerID, online.PlayerID)
	assert.Equal(t, a.PlayerName, online.PlayerName)

	// 新连接接管了原身份，临时身份不留痕迹
	client := srv.GetClientByID(a.PlayerID)
	require.NotNil(t, client)
	assert.Equal(t, a.PlayerID, client.GetID())
	assert.Equal(t, a.PlayerName, client.GetName())
	assert.Equal(t, created.RoomCode, client.GetRoom())
	assert.Nil(t, srv.GetClientByID(temp.PlayerID))
	assert.Nil(t, srv.sessionManager.GetSession(temp.PlayerID))
	assert.True(t, srv.sessionManager.IsOnline(a.PlayerID))
	assert.Equal(t, 2, srv.GetOnlineCount())

	// 房间里 A 的座位重新挂上了连接，后续广播能送达
	room := srv.roomManager.GetRoom(created.RoomCode)
	require.NotNil(t, room)
	room.Broadcast(codec.MustNewMessage(protocol.MsgOnlineCount, protocol.OnlineCountPayload{Count: 42}))
	count, err := codec.ParsePayload[protocol.OnlineCountPayload](readUntil(t, connA2, protocol.MsgOnlineCount))
	require.NoError(t, err)
	assert.Equal(t, 42, count.Count)

	// 重连后的连接再次断开：会话应按原玩家 ID 标记离线，注册表里不留残余
	require.NoError(t, connA2.Close())
	readUntil(t, connB, protocol.MsgPlayerOffline)
	assert.False(t, srv.sessionManager.IsOnline(a.PlayerID))
	assert.Nil(t, srv.GetClientByID(a.PlayerID))
	require.Eventually(t, func() bool { return srv.GetOnlineCount() == 1 },
		5*time.Second, 10*time.Millisecond)
}

func TestReconnect_SupersedesStillOpenConnection(t *testing.T) {
	t.Parallel()

	srv, wsURL := newTestServer(t, nil)

	connOld, a := dial(t, wsURL)

	// 旧连接还没断（比如网络假死），新连接已经带着令牌重连上来
	connNew, _ := dial(t, wsURL)
	send(t, connNew, protocol.MsgReconnect, protocol.ReconnectPayload{
		Token:    a.ReconnectToken,
		PlayerID: a.PlayerID,
	})
	readUntil(t, connNew, protocol.MsgReconnected)

	// 旧连接被服务端关闭
	require.NoError(t, connOld.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, _, err := connOld.ReadMessage()
	require.Error(t, err)

	// 旧连接的断开处理不能把新连接的会话标成离线，也不能注销新连接
	require.Eventually(t, func() bool { return len(srv.semaphore) == 1 },
		5*time.Second, 10*time.Millisecond)
	assert.True(t, srv.sessionManager.IsOnline(a.PlayerID))
	assert.NotNil(t, srv.GetClientByID(a.PlayerID))
	assert.Equal(t, 1, srv.GetOnlineCount())
}

func TestReconnect_InvalidToken(t *testing.T) {
	t.Parallel()

	srv, wsURL := newTestServer(t, nil)

	_, a := dial(t, wsURL)
	conn, temp := dial(t, wsURL)
	send(t, conn, protocol.MsgReconnect, protocol.ReconnectPayload{Token: "bogus", PlayerID: a.PlayerID})
	readUntil(t, conn, protocol.MsgError)

	// 身份没有被改写
	client := srv.GetClientByID(temp.PlayerID)
	require.NotNil(t, client)
	assert.Equal(t, temp.PlayerID, client.GetID())
}

// 发送缓冲区写满时 SendMessage 会关闭连接；与并发的 SendMessage / Close 交错时
// 不能向已关闭的通道写入（在 -race 下运行）。
func TestClient_SendMessage_ConcurrentWithClose(t *testing.T) {
	t.Parallel()

	msg := codec.MustNewMessage(protocol.MsgOnlineCount, protocol.OnlineCountPayload{Count: 1})

	for range 200 {
		client := &Client{ID: "p1", send: make(chan []byte, 1)}

		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() { client.SendMessage(msg) })
		}
		wg.Go(client.Close)
		wg.Wait()

		assert.True(t, client.closed)
	}
}

// readMatching 读取消息直到 match 返回 true，其间的其他消息丢弃。
func readMatching[T any](t *testing.T, conn *websocket.Conn, want protocol.MessageType, match func(*T) bool) *T {
	t.Helper()

	for {
		payload, err := codec.ParsePayload[T](readUntil(t, conn, want))
		require.NoError(t, err)
		if match(payload) {
			return payload
		}
	}
}

// 对局进行中掉线再重连：重连回来的玩家要拿到对局快照和自己的回合提示，并且能继续出牌。
func TestReconnect_MidGame(t *testing.T) {
	t.Parallel()

	srv, wsURL := newTestServer(t, nil)

	// 三人进房并准备，开始对局
	conns := make(map[string]*websocket.Conn, 3)
	names := make(map[string]string, 3)
	tokens := make(map[string]string, 3)
	ids := make([]string, 0, 3)
	var roomCode string
	for i := range 3 {
		conn, p := dial(t, wsURL)
		conns[p.PlayerID] = conn
		names[p.PlayerID] = p.PlayerName
		tokens[p.PlayerID] = p.ReconnectToken
		ids = append(ids, p.PlayerID)

		if i == 0 {
			send(t, conn, protocol.MsgCreateRoom, nil)
			created, err := codec.ParsePayload[protocol.RoomCreatedPayload](readUntil(t, conn, protocol.MsgRoomCreated))
			require.NoError(t, err)
			roomCode = created.RoomCode
		} else {
			send(t, conn, protocol.MsgJoinRoom, protocol.JoinRoomPayload{RoomCode: roomCode})
			readUntil(t, conn, protocol.MsgRoomJoined)
		}
	}
	for _, id := range ids {
		send(t, conns[id], protocol.MsgReady, nil)
	}

	// 第一个被问到的人叫地主，另外两人不抢，他成为地主并先出牌
	first := readMatching(t, conns[ids[0]], protocol.MsgBidTurn, func(*protocol.BidTurnPayload) bool { return true })
	landlord := first.PlayerID
	require.Contains(t, ids, landlord)
	send(t, conns[landlord], protocol.MsgBid, protocol.BidPayload{Bid: true})

	// 找一个不是地主的人当观察者，从他的消息流里看接下来轮到谁
	var observer string
	for _, id := range ids {
		if id != landlord {
			observer = id
			break
		}
	}
	second := readMatching(t, conns[observer], protocol.MsgBidTurn, func(p *protocol.BidTurnPayload) bool {
		return p.PlayerID != landlord
	})
	send(t, conns[second.PlayerID], protocol.MsgBid, protocol.BidPayload{Bid: false})
	third := readMatching(t, conns[observer], protocol.MsgBidTurn, func(p *protocol.BidTurnPayload) bool {
		return p.PlayerID != landlord && p.PlayerID != second.PlayerID
	})
	send(t, conns[third.PlayerID], protocol.MsgBid, protocol.BidPayload{Bid: false})

	turn := readMatching(t, conns[observer], protocol.MsgPlayTurn, func(*protocol.PlayTurnPayload) bool { return true })
	require.Equal(t, landlord, turn.PlayerID)

	// 轮到地主出牌时他掉线了
	require.NoError(t, conns[landlord].Close())
	offline := readMatching(t, conns[observer], protocol.MsgPlayerOffline, func(*protocol.PlayerOfflinePayload) bool { return true })
	require.Equal(t, landlord, offline.PlayerID)

	// 掉线期间房间和对局都还在
	require.NotNil(t, srv.roomManager.GetRoom(roomCode))
	require.NotNil(t, srv.handler.GetGameSession(roomCode))

	// 地主重连
	conn, _ := dial(t, wsURL)
	send(t, conn, protocol.MsgReconnect, protocol.ReconnectPayload{Token: tokens[landlord], PlayerID: landlord})

	re, err := codec.ParsePayload[protocol.ReconnectedPayload](readUntil(t, conn, protocol.MsgReconnected))
	require.NoError(t, err)
	assert.Equal(t, landlord, re.PlayerID)
	assert.Equal(t, names[landlord], re.PlayerName)
	assert.Equal(t, roomCode, re.RoomCode)

	// 对局快照：出牌阶段、轮到自己、地主 20 张手牌、三人都在线
	require.NotNil(t, re.GameState, "重连响应应带对局快照")
	state := re.GameState
	assert.Equal(t, "playing", state.Phase)
	assert.Equal(t, landlord, state.CurrentTurn)
	assert.True(t, state.MustPlay)
	require.Len(t, state.Hand, 20)
	assert.Len(t, state.BottomCards, 3)
	require.Len(t, state.Players, 3)
	for _, p := range state.Players {
		assert.True(t, p.Online, "玩家 %s 应显示在线", p.Name)
		assert.Equal(t, p.ID == landlord, p.IsLandlord)
	}

	// 其他人收到上线通知
	online := readMatching(t, conns[observer], protocol.MsgPlayerOnline, func(*protocol.PlayerOnlinePayload) bool { return true })
	assert.Equal(t, landlord, online.PlayerID)

	// 快照之后补发回合提示
	resent := readMatching(t, conn, protocol.MsgPlayTurn, func(*protocol.PlayTurnPayload) bool { return true })
	assert.Equal(t, landlord, resent.PlayerID)
	assert.True(t, resent.MustPlay)
	assert.Positive(t, resent.Timeout)

	// 重连后继续出牌：打出最小的一张单牌
	smallest := state.Hand[0]
	for _, c := range state.Hand {
		if c.Rank < smallest.Rank {
			smallest = c
		}
	}
	send(t, conn, protocol.MsgPlayCards, protocol.PlayCardsPayload{Cards: []protocol.CardInfo{smallest}})

	// 自己和其他人都收到这手牌，出牌人是地主原来的身份
	for _, c := range []*websocket.Conn{conn, conns[observer]} {
		played := readMatching(t, c, protocol.MsgCardPlayed, func(*protocol.CardPlayedPayload) bool { return true })
		assert.Equal(t, landlord, played.PlayerID)
		assert.Equal(t, names[landlord], played.PlayerName)
		assert.Equal(t, []protocol.CardInfo{smallest}, played.Cards)
		assert.Equal(t, 19, played.CardsLeft)
	}

	// 对局继续：轮到下一个人
	next := readMatching(t, conn, protocol.MsgPlayTurn, func(*protocol.PlayTurnPayload) bool { return true })
	assert.NotEqual(t, landlord, next.PlayerID)
}
