Output docs/demo.gif

Require claude

Set Shell "bash"
Set FontSize 15
Set Width 1400
Set Height 820
Set TypingSpeed 30ms
Set Theme "GitHub Dark"

Hide
Type "D=$PWD/demo; cd $(mktemp -d) && claude --mcp-config $D/mcp.json --strict-mcp-config --restricted --tools '' --allowedTools 'mcp__pg-doctor__*' --permission-mode default --effort high"
Enter
Wait+Screen@30s /trust this folder/
Sleep 1500ms
Down
Enter
Sleep 8s
Ctrl+L
Sleep 1s
Show

Sleep 1s
Type "The order history page in our shop got slow. Find out why using pg-doctor, and keep the answer short."
Sleep 500ms
Enter
Wait+Screen@3m /Called pg-doctor/
Sleep 30s
