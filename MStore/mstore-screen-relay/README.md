# MStore Screen Relay (Go WebSocket TLS Relay)

Server WebSocket Relay siêu nhẹ (~10 MB RAM) viết bằng Go, ghép cặp 1-1 độ trễ thấp giữa **TV Box (`MStore`)** và **PC (`MStore Remote.pyw`) / Điện thoại (`MStoreRemoteControl`)**.

Chạy tự chủ 24/7 trên **VPS Linux (Debian/Ubuntu/Armbian — ARM64 / x86_64)** với SSL/TLS trực tiếp trên cổng `8080` (không cần Nginx/Caddy).

## Endpoints
- `GET /` hoặc `GET /health` → trả `200 OK` JSON trạng thái server (`activeRooms`, `uptimeSec`, `version`).
- `GET /ws?room=<roomId>&role=<device|viewer>&token=<token>&secret=<secret>` → kết nối WebSocket chuyển tiếp:
  - **Binary**: luồng video H.264 / JPEG từ `device` → `viewer` (non-blocking drop khi nghẽn để luôn giữ độ trễ thấp và RAM ổn định).
  - **Text/JSON**: phím điều khiển Remote & trạng thái phòng (`waiting_device`, `waiting_viewer`, `paired`, `viewer_left`, `device_left`, `session_expired`).

## Biến môi trường (`/etc/mstore-screen-relay.env`)
- `PORT`: cổng lắng nghe (mặc định `8080`).
- `MAX_ROOMS`: số phòng đồng thời tối đa (mặc định `32`).
- `MAX_SESSION_MIN`: thời lượng tối đa mỗi phiên live tính bằng phút (mặc định `30`).
- `RELAY_SECRET`: khóa bảo mật bắt buộc cho `/ws` (client gửi qua `?secret=...` hoặc header `X-Relay-Secret`).
- `TLS_CERT_FILE` & `TLS_KEY_FILE`: đường dẫn cặp chứng chỉ SSL (`fullchain.pem`, `privkey.pem`). Khi khai báo, server chạy HTTPS/WSS trực tiếp và **tự động nạp lại chứng chỉ mới** sau khi gia hạn mà không cần khởi động lại.

## Build & chạy trực tiếp trên Linux
```bash
CGO_ENABLED=0 go build -ldflags='-s -w' -o /usr/local/bin/mstore-screen-relay .
PORT=8080 /usr/local/bin/mstore-screen-relay
```
