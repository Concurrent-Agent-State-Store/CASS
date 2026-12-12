| scenario | strategy | checker | faultstats | result | measured |
|---|---|---|---|---|---|
| agent-crash | occ | PASS | PASS | PASS | lease free after -1 ms (-1 under occ: no lease) |
| agent-crash | locking | PASS | PASS | PASS | lease free after 2007 ms (-1 under occ: no lease) |
| storage-restart | occ | PASS | PASS | PASS | recovery 118 ms, down 2180 ms, epoch 2, unavailableMs 12197 |
| storage-restart | locking | PASS | PASS | PASS | recovery 125 ms, down 2197 ms, epoch 2, unavailableMs 13292 |
| lost-response | occ | PASS | PASS | PASS | p=0.1, 15 replies dropped, 14 requestIds retried |
| lost-response | locking | PASS | PASS | PASS | p=0.1, 13 replies dropped, 11 requestIds retried |
| rogue-renewer | locking | PASS | PASS | PASS | held/blocked ms per cut-off: 8015/8002 (max lifetime 8s) |
