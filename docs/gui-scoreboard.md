# Control panel scoreboard

**85 of 100 points.** Tests measured 85 of 85. A person gave 0 of 15.

This file is written by a test that uses the real panel with a real Hub and real files:
`go test ./internal/scoreboard -update` in the directory `gui`. Do not edit it by hand.
The points for your review change only in [gui-review.json](gui-review.json), and only after a person decided.

## A. Everything can be set

| Row | Score | Checks | What is checked |
| --- | --- | --- | --- |
| A1 Settings coverage | 14 / 14 | 35 of 35 | each value of config.json changes on the disk after an edit in the panel |
| A2 `config` commands | 6 / 6 | 16 of 16 | each `webjjonku config` command has a control that works, and the panel shows what `config show` prints |
| A3 Other commands | 10 / 10 | 9 of 9 | `up`, `down`, `serve`, `status`, `rotate-link`, `revoke`, `doctor`, `failures`, and `update` have the same effect from the panel |

## B. Things are easy to find

| Row | Score | Checks | What is checked |
| --- | --- | --- | --- |
| B1 Clicks | 8 / 8 | 35 of 35 | each setting is ready to use after at most 3 clicks from the first page |
| B2 Search by name | 7 / 7 | 35 of 35 | the English name, the Korean name, the command, and the config.json path find each setting |
| B3 Search by need | 5 / 5 | 24 of 24 | 24 everyday phrases find the right setting |
| B4 Your review: finding | 0 / 5 | your decision | you say that you find what you look for |

## C. The words are clear

| Row | Score | Checks | What is checked |
| --- | --- | --- | --- |
| C1 Label and help | 4 / 4 | 35 of 35 | each setting has a name and an explanation in both languages, and no sentence lacks Korean |
| C2 Plain words | 3 / 3 | 48 of 48 | names and explanations are short, and hold no term from the list of program terms |
| C3 Errors | 3 / 3 | 30 of 30 | each error says in both languages what to do next |
| C4 Your review: wording | 0 / 10 | your decision | you say that the words are clear |

## D. Changes are safe

| Row | Score | Checks | What is checked |
| --- | --- | --- | --- |
| D1 Risk confirmation | 4 / 4 | 13 of 13 | each change that opens access asks first, and Cancel changes nothing |
| D2 Invalid input | 3 / 3 | 20 of 20 | each bad value shows an error at its field and never reaches the disk |
| D3 Save feedback | 3 / 3 | 37 of 37 | each save says so, and Undo brings the earlier value back |
| D4 Restart notice | 3 / 3 | 37 of 37 | each change that needs a restart is listed, a restart applies it, and a restart that cannot work is refused |
| D5 Secrets hidden | 2 / 2 | 2 of 2 | no secret is on the page before you ask for it |

## E. It works for every person and computer

| Row | Score | Checks | What is checked |
| --- | --- | --- | --- |
| E1 Keyboard | 4 / 4 | 20 of 20 | the Tab key reaches every control, and each kind of control works without a mouse |
| E2 Names | 2 / 2 | 12 of 12 | a screen reader can name every control in both languages (macOS and Windows) |
| E3 Sizes | 2 / 2 | 6 of 6 | each page and each dialog fits in a small, a medium, and a wide window that is low, in both languages |
| E4 Platforms | 2 / 2 | 7 of 7 | the program builds without cgo for Windows, macOS, Linux, and the browser |

## Checks that do not pass

Every automatic check passes.
