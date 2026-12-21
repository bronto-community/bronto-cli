# Monitors and dashboards: who a monitor paged, then a dashboard from a
# manifest, checked and previewed before anything is written. The manifest
# is docs/tapes/files/checkout-errors.yaml.
Output dashboards.webm
Output dashboards.txt
Source settings.tape
# The manifest scene is about 23 rows (the YAML is 12); 800 px gives 25.
Set Height 800
Require bronto

Type `bronto monitors notifications "High 5xx rate on checkout" --since 7d`
Sleep 300ms
Enter
Wait
Sleep 3s

Hide
Ctrl+L
Sleep 200ms
Show

Type "cat checkout-errors.yaml"
Sleep 300ms
Enter
Wait
Sleep 2.5s
Type "bronto dashboards validate -f checkout-errors.yaml"
Sleep 300ms
Enter
Wait
Sleep 1.5s
Type "bronto dashboards apply -f checkout-errors.yaml --dry-run"
Sleep 300ms
Enter
Wait
Sleep 3.5s
Screenshot dashboards.png
Sleep 500ms
