# Khởi động lại (restart)
sudo systemctl restart metanode-execution-0

# Dừng (graceful stop — chờ tối đa 90s để flush DB sạch, tránh hỏng data)
sudo systemctl stop metanode-execution-0

# Khởi động
sudo systemctl start metanode-execution-0

# Xem trạng thái & log
sudo systemctl status metanode-execution-0
tail -f /opt/metanode/node-0/logs/execution/$(date +%F)/execution.log

# Kiểm tra nhanh block hiện tại qua RPC
curl -s -X POST http://127.0.0.1:10746 -H "Content-Type: application/json" \
  -d '{"jsonrpc":"2.0","method":"eth_blockNumber","params":[],"id":1}'