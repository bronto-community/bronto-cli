# Ask: a question becomes a bronto search, shown and confirmed before it
# runs; piped or with -o json, only the plan comes back. The mock answers
# as the LLM endpoint with canned plans (docs/testdata/mock/ask.json).
Output ask.webm
Output ask.txt
Source settings.tape
Require bronto

Type `bronto ask "5xx errors by host in checkout in the last hour"`
Sleep 300ms
Enter
# The [Y/n] prompt isn't a shell prompt, so Wait would time out here.
Sleep 2.5s
Type "y"
Sleep 400ms
Enter
Wait
Sleep 3s

Hide
Ctrl+L
Sleep 200ms
Show

Type `bronto ask "slow payment requests from checkout today" -o json`
Sleep 300ms
Enter
Wait
Sleep 4s
Screenshot ask.png
Sleep 500ms
