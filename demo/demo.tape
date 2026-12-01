Output docs/demo.gif

Require claude

Set Shell "bash"
Set FontSize 15
Set Width 1400
Set Height 820
Set TypingSpeed 30ms
Set Theme "GitHub Dark"

Type "claude --mcp-config demo/mcp.json --strict-mcp-config --allowedTools 'mcp__pg-doctor__*'"
Enter
Sleep 4s
Type "The order history page in our shop got slow. Find out why using pg-doctor."
Sleep 500ms
Enter
Wait+Screen@4m /CREATE INDEX/
Sleep 8s
