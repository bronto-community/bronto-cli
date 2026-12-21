# Sending data: one event, then a log file streamed from stdin, then the
# events back in a search. app.log is docs/tapes/files/app.log, the newest
# staging/checkout-service events of the mock world, so the search shows
# what was sent.
Output send.webm
Output send.txt
Source settings.tape
# The first scene is 9 rows; 440 px gives about 11.
Set Height 440
Require bronto

Type "bronto send -d staging/checkout-service -m 'deploy finished'"
Sleep 300ms
Enter
Wait
Sleep 1.5s
Type "cat app.log"
Sleep 300ms
Enter
Wait
Sleep 2s
Type "cat app.log | bronto send -d staging/checkout-service --tag env=staging"
Sleep 300ms
Enter
Wait
Sleep 2s

Hide
Ctrl+L
Sleep 200ms
Show

Type "bronto search -d staging/checkout-service -n 3 --fields @time,host,status,duration_ms,message"
Sleep 300ms
Enter
Wait
Sleep 3.5s
Screenshot send.png
Sleep 500ms
