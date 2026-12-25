# MStore Screen Relay (Go WebSocket Relay)

Server WebSocket Relay siêu nhẹ (~10–15 MB RAM) ghép cặp 1-1 giữa **TV Box (`MStore`)** và **PC (`MStore Remote.pyw`) / Điện thoại (`MStoreRemoteControl`)**.

Không phụ thuộc nhà cung cấp nào: chạy được trên **Back4App Containers**, **Render**, **Koyeb**, **VPS (Docker)** hoặc máy tính cá nhân.

## Endpoints
- `GET /` hoặc `GET /health` → trả `200 OK` JSON trạng thái server.
- `GET /ws?room=<roomId>&role=<device|viewer>&token=<token>` → kết nối WebSocket chuyển tiếp:
  - **Binary**: luồng video H.264 từ `device` → `viewer` (tự drop frame nếu viewer nghẽn để không trễ và không tràn RAM).
  - **Text/JSON**: phím điều khiển Remote & trạng thái phòng (`waiting_device`, `waiting_viewer`, `paired`, `viewer_left`, `device_left`, `session_expired`).

## Biến môi trường tùy chọn
- `PORT`: cổng lắng nghe (mặc định `8080`, Back4App/Render tự truyền).
- `MAX_ROOMS`: số phòng đồng thời tối đa (mặc định `32`).
- `MAX_SESSION_MIN`: thời lượng tối đa mỗi phiên live tính bằng phút (mặc định `30`).
- `RELAY_SECRET`: mật khẩu chung tùy chọn (nếu đặt, client cần gửi `&secret=...` hoặc header `X-Relay-Secret`).

## Deploy lên Back4App Containers (2 phút)
1. Vào [Back4App Containers](https://dashboard.back4app.com/apps) → **Build new app** → **Containers as a Service**.
2. Kết nối GitHub và chọn repo chứa thư mục này.
3. Giữ nguyên **Port: `8080`**, **Plan: Free** → bấm **Create App**.
4. Khi deploy xong, mở thử `https://<ten-app>.b4a.run/health` → thấy `"ok": true` là thành công!
5. Địa chỉ Relay URL để điền vào `MStore Remote.pyw` và app điện thoại sẽ là:
   `wss://<ten-app>.b4a.run/ws`
