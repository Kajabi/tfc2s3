# Records docs/demo.gif and the screenshots in docs/ with https://github.com/charmbracelet/vhs
#
#   go build -tags demo -o tfc2s3 . && go run ./internal/tfctest/demo &
#   vhs docs/demo.tape
#   go build -o tfc2s3 .
#
# The demo build sends every request to the demo server instead of Terraform
# Cloud (see internal/tfc/demo.go), so the screen shows the host names and
# links a real user sees while everything on it is fictional.

Output docs/demo.gif

Set Shell bash
Set FontSize 16
Set Width 1200
Set Height 780
Set Padding 28
Set Theme "Catppuccin Mocha"
Set TypingSpeed 45ms
Set WaitTimeout 30s

Hide
Type `export HOME="$(mktemp -d)" PATH="$PWD:$PATH" TFC2S3_DEMO_SERVER=localhost:8765 PS1='$ ' && unset TFE_TOKEN TF_CLOUD_HOSTNAME TF_TOKEN_app_terraform_io AWS_PROFILE && cd "$HOME" && clear`
Enter
Sleep 500ms
Show

Type "tfc2s3"
Sleep 600ms
Enter

Wait+Screen /API token/
Sleep 1.5s
Type "test-token"
Sleep 600ms
Screenshot docs/token.png
Enter

Wait+Screen /Save this token/
Sleep 1.2s
Enter

Wait+Screen /Which workspaces/
Sleep 1.5s
Down
Sleep 500ms
Enter

Wait+Screen /Which tag/
Sleep 1s
Down 2
Sleep 600ms
Screenshot docs/workspaces.png
Enter

Wait+Screen /Where should the state go/
Sleep 1s
Type "./terraform-state"
Sleep 500ms
Enter

Wait+Screen /How should the files be named/
Sleep 1.2s
Enter

Wait+Screen /earlier state version/
Sleep 1.2s
Enter

Wait+Screen /rehearsal or the real cutover/
Sleep 1.5s
Enter

Wait+Screen /Ready/
Sleep 2s
Screenshot docs/review.png
Down
Sleep 600ms
Enter

Wait+Screen /for real now/
Sleep 1.8s
Enter

Wait+Screen /without the questions/
Sleep 1s
Screenshot docs/done.png
Sleep 4s
