package transport

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"

	"github.com/palemoky/fight-the-landlord/internal/protocol"
	"github.com/palemoky/fight-the-landlord/internal/protocol/codec"
)

var upgrader = websocket.Upgrader{}

func echoHandler(w http.ResponseWriter, r *http.Request) {
	c, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = c.Close() }()
	for {
		mt, message, err := c.ReadMessage()
		if err != nil {
			break
		}
		// simple echo
		_ = c.WriteMessage(mt, message)
	}
}

func TestClient_ConnectAndSend(t *testing.T) {
	// Start a mock WS server that echoes messages
	s := httptest.NewServer(http.HandlerFunc(echoHandler))
	defer s.Close()

	// Convert http URL to ws URL
	wsURL := "ws" + strings.TrimPrefix(s.URL, "http")

	client := NewClient(wsURL)
	assert.NotNil(t, client)

	// Connect
	err := client.Connect()
	assert.NoError(t, err)
	defer client.Close()

	// Wait for connection to establish
	time.Sleep(100 * time.Millisecond)
	assert.True(t, client.IsConnected())

	// Send a message
	msg := codec.MustNewMessage(protocol.MsgPing, protocol.PingPayload{Timestamp: 123456})
	err = client.SendMessage(msg)
	assert.NoError(t, err)

	// Receive echo (blocks until message)
	// Since we are using an echo server, we expect to get the binary message back.
	// But client.readPump logic tries to Decode it.
	// The echo server sends back exactly what we sent (BinaryMessage).
	// So protocol.Decode should work if it's a valid message.

	receivedMsg, err := client.ReceiveWithTimeout(1 * time.Second)
	assert.NoError(t, err)
	assert.NotNil(t, receivedMsg)
	assert.Equal(t, protocol.MsgPing, receivedMsg.Type)
}

func connectedMsg(id, name, token string) *protocol.Message {
	return codec.MustNewMessage(protocol.MsgConnected, protocol.ConnectedPayload{
		PlayerID:       id,
		PlayerName:     name,
		ReconnectToken: token,
	})
}

func TestHandleInternalMessage_ConnectedSetsIdentity(t *testing.T) {
	c := NewClient("ws://unused")

	isReconnected, swallow := c.handleInternalMessage(connectedMsg("p1", "Alice", "tok1"))

	assert.False(t, isReconnected)
	assert.False(t, swallow)
	assert.Equal(t, "p1", c.PlayerID)
	assert.Equal(t, "Alice", c.PlayerName)
	assert.Equal(t, "tok1", c.ReconnectToken)
}

// 重连时新连接握手下发的是临时身份，不能覆盖原来的玩家 ID 和令牌，
// 否则随后发出的重连请求带的就是新身份。
func TestHandleInternalMessage_ConnectedWhileReconnectingKeepsIdentity(t *testing.T) {
	c := NewClient("ws://unused")
	c.handleInternalMessage(connectedMsg("p1", "Alice", "tok1"))
	c.reconnecting.Store(true)

	isReconnected, swallow := c.handleInternalMessage(connectedMsg("temp", "Stranger", "tok-temp"))

	assert.False(t, isReconnected)
	assert.True(t, swallow, "临时身份的握手消息不应交给界面")
	assert.Equal(t, "p1", c.PlayerID)
	assert.Equal(t, "Alice", c.PlayerName)
	assert.Equal(t, "tok1", c.ReconnectToken)

	// 服务端确认重连
	isReconnected, swallow = c.handleInternalMessage(codec.MustNewMessage(protocol.MsgReconnected,
		protocol.ReconnectedPayload{PlayerID: "p1", PlayerName: "Alice"}))
	assert.True(t, isReconnected)
	assert.False(t, swallow)
	assert.False(t, c.IsReconnecting())
	assert.Nil(t, c.pendingIdentity)
	assert.Equal(t, "p1", c.PlayerID)
}

// 原会话恢复不了（令牌过期、服务端重启）时，退回到新连接自己的身份。
func TestHandleInternalMessage_ReconnectRejectedFallsBackToNewIdentity(t *testing.T) {
	c := NewClient("ws://unused")
	c.handleInternalMessage(connectedMsg("p1", "Alice", "tok1"))
	c.reconnecting.Store(true)
	c.handleInternalMessage(connectedMsg("temp", "Stranger", "tok-temp"))

	_, swallow := c.handleInternalMessage(codec.NewErrorMessageWithText(protocol.ErrCodeUnknown, "重连令牌无效或已过期"))

	assert.False(t, swallow, "错误提示仍应交给界面")
	assert.Equal(t, "temp", c.PlayerID)
	assert.Equal(t, "Stranger", c.PlayerName)
	assert.Equal(t, "tok-temp", c.ReconnectToken)
	assert.Nil(t, c.pendingIdentity)
}

// 平时收到的错误消息不应改动身份。
func TestHandleInternalMessage_ErrorOutsideReconnectLeavesIdentity(t *testing.T) {
	c := NewClient("ws://unused")
	c.handleInternalMessage(connectedMsg("p1", "Alice", "tok1"))

	c.handleInternalMessage(codec.NewErrorMessage(protocol.ErrCodeUnknown))

	assert.Equal(t, "p1", c.PlayerID)
	assert.Equal(t, "tok1", c.ReconnectToken)
}
