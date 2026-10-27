#!/bin/bash
PASS="mysecretpassword"
LOG_FILE="/opt/metanode/node-0/logs/execution/2026-10-27/execution.log"

echo "🚀 [Auto-Recover] Bắt đầu lắng nghe và tự động giải phóng commit mất payload..."

# Xử lý commit đang kẹt hiện tại trước
LAST_HALT=$(grep -a "CONSENSUS-HALT-TX-PAYLOAD-LOST" "$LOG_FILE" | tail -n 1)
if [ -n "$LAST_HALT" ]; then
    COMMIT=$(echo "$LAST_HALT" | sed -n 's/.*Failed to deliver commit \([0-9]\+\).*/\1/p')
    if [ -n "$COMMIT" ]; then
        echo "⚡ [Auto-Recover] Khởi động attest cho commit đang kẹt: $COMMIT"
        curl -s -X POST http://192.168.1.231:10746 -H "Content-Type: application/json" -d "{\"jsonrpc\":\"2.0\",\"method\":\"admin_attestPayloadLossForCommit\",\"params\":[\"$PASS\", $COMMIT],\"id\":1}" >/dev/null &
        curl -s -X POST http://192.168.1.231:10747 -H "Content-Type: application/json" -d "{\"jsonrpc\":\"2.0\",\"method\":\"admin_attestPayloadLossForCommit\",\"params\":[\"$PASS\", $COMMIT],\"id\":1}" >/dev/null &
        curl -s -X POST http://192.168.1.230:10748 -H "Content-Type: application/json" -d "{\"jsonrpc\":\"2.0\",\"method\":\"admin_attestPayloadLossForCommit\",\"params\":[\"$PASS\", $COMMIT],\"id\":1}" >/dev/null &
        curl -s -X POST http://192.168.1.230:10749 -H "Content-Type: application/json" -d "{\"jsonrpc\":\"2.0\",\"method\":\"admin_attestPayloadLossForCommit\",\"params\":[\"$PASS\", $COMMIT],\"id\":1}" >/dev/null &
        wait
    fi
fi

# Lắng nghe thời gian thực các commit tiếp theo
tail -Fn 50 "$LOG_FILE" 2>/dev/null | while read -r line; do
    if echo "$line" | grep -q "CONSENSUS-HALT-TX-PAYLOAD-LOST.*Failed to deliver commit"; then
        COMMIT=$(echo "$line" | sed -n 's/.*Failed to deliver commit \([0-9]\+\).*/\1/p')
        if [ -n "$COMMIT" ]; then
            echo "⚡ [Auto-Recover] Phát hiện commit $COMMIT bị mất payload. Đang giải cứu..."
            curl -s -X POST http://192.168.1.231:10746 -H "Content-Type: application/json" -d "{\"jsonrpc\":\"2.0\",\"method\":\"admin_attestPayloadLossForCommit\",\"params\":[\"$PASS\", $COMMIT],\"id\":1}" >/dev/null &
            curl -s -X POST http://192.168.1.231:10747 -H "Content-Type: application/json" -d "{\"jsonrpc\":\"2.0\",\"method\":\"admin_attestPayloadLossForCommit\",\"params\":[\"$PASS\", $COMMIT],\"id\":1}" >/dev/null &
            curl -s -X POST http://192.168.1.230:10748 -H "Content-Type: application/json" -d "{\"jsonrpc\":\"2.0\",\"method\":\"admin_attestPayloadLossForCommit\",\"params\":[\"$PASS\", $COMMIT],\"id\":1}" >/dev/null &
            curl -s -X POST http://192.168.1.230:10749 -H "Content-Type: application/json" -d "{\"jsonrpc\":\"2.0\",\"method\":\"admin_attestPayloadLossForCommit\",\"params\":[\"$PASS\", $COMMIT],\"id\":1}" >/dev/null &
            wait
            echo "✅ [Auto-Recover] Đã attest thành công cho commit $COMMIT"
        fi
    fi
done
