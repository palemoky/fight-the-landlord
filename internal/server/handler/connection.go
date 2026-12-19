package handler

import (
	"log"
	"time"

	"github.com/palemoky/fight-the-landlord/internal/protocol"
	"github.com/palemoky/fight-the-landlord/internal/protocol/codec"
	"github.com/palemoky/fight-the-landlord/internal/types"
)

// handlePing 处理心跳消息
func (h *Handler) handlePing(client types.ClientInterface, msg *protocol.Message) {
	payload, err := codec.ParsePayload[protocol.PingPayload](msg)
	if err != nil {
		return
	}

	// 立即回复 pong
	client.SendMessage(codec.MustNewMessage(protocol.MsgPong, protocol.PongPayload{
		ClientTimestamp: payload.Timestamp,
		ServerTimestamp: time.Now().UnixMilli(),
	}))
}

// handleReconnect 处理断线重连
func (h *Handler) handleReconnect(client types.ClientInterface, msg *protocol.Message) {
	payload, err := codec.ParsePayload[protocol.ReconnectPayload](msg)
	if err != nil {
		client.SendMessage(codec.NewErrorMessage(protocol.ErrCodeInvalidMsg))
		return
	}

	// 验证重连令牌
	if !h.sessionManager.CanReconnect(payload.Token, payload.PlayerID) {
		client.SendMessage(codec.NewErrorMessageWithText(protocol.ErrCodeUnknown, "重连令牌无效或已过期"))
		return
	}

	// 获取旧会话
	session := h.sessionManager.GetSession(payload.PlayerID)
	if session == nil {
		client.SendMessage(codec.NewErrorMessageWithText(protocol.ErrCodeUnknown, "会话不存在"))
		return
	}

	// 新连接握手时拿到的是一个临时身份。它若已经用临时身份进了房间或匹配队列，
	// 那些状态是按临时 ID 记录的，换身份后就对不上了，因此不允许再重连。
	tempID := client.GetID()
	if tempID != session.PlayerID {
		if client.GetRoom() != "" {
			client.SendMessage(codec.NewErrorMessageWithText(protocol.ErrCodeUnknown, "已在房间中，无法重连"))
			return
		}
		if h.matcher != nil {
			h.matcher.RemoveFromQueue(client)
		}
	}

	// 让新连接接管原会话的身份：此后 client.GetID() 返回原玩家 ID，
	// 房间和对局里按玩家 ID 记录的状态才能对上。
	h.server.RebindClient(client, session.PlayerID, session.PlayerName)

	// 临时身份的会话不再有人使用
	if tempID != session.PlayerID {
		h.sessionManager.DeleteSession(tempID)
	}

	// 标记会话上线
	h.sessionManager.SetOnline(session.PlayerID)

	// 构建重连响应
	reconnectPayload := protocol.ReconnectedPayload{
		PlayerID:   session.PlayerID,
		PlayerName: session.PlayerName,
	}

	// 如果断线前在房间中，恢复房间信息
	h.tryRestoreRoomState(client, session.PlayerID, &reconnectPayload)

	// 发送重连成功消息
	client.SendMessage(codec.MustNewMessage(protocol.MsgReconnected, reconnectPayload))

	// 快照恢复后，若正轮到该玩家，补发当前回合通知，恢复其操作提示与倒计时（快照本身不含 IsGrab / 剩余时间等回合信息）。须在 MsgReconnected 之后发送，确保客户端先应用快照、再设置回合提示。
	if reconnectPayload.GameState != nil && reconnectPayload.GameState.CurrentTurn == session.PlayerID {
		if gameSession := h.GetGameSession(reconnectPayload.RoomCode); gameSession != nil {
			gameSession.ResendTurnTo(client)
		}
	}

	log.Printf("🔄 玩家 %s (%s) 重连成功", session.PlayerName, session.PlayerID)
}

// tryRestoreRoomState 尝试恢复房间状态
func (h *Handler) tryRestoreRoomState(client types.ClientInterface, playerID string, payload *protocol.ReconnectedPayload) {
	// 以房间里的座位为准查找，而不是依赖会话里记录的房间号
	room := h.roomManager.GetRoomByPlayerID(playerID)
	if room == nil {
		return
	}

	// 重连到房间（内部会设置 client 的房间号）
	if err := h.roomManager.ReconnectPlayer(room.Code, client); err != nil {
		log.Printf("重连到房间失败: %v", err)
		return
	}

	payload.RoomCode = room.Code

	// 如果游戏正在进行，恢复游戏状态
	if gameSession := h.GetGameSession(room.Code); gameSession != nil {
		payload.GameState = gameSession.BuildGameStateDTO(playerID, h.sessionManager)
	}
}
