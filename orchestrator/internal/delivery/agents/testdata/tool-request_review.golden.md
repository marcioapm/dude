# request_review

Ask people for a review of one of your task's pull requests, on GitHub, as dude. Only the repository's collaborators: anyone else is refused and named. The result says who was asked now (logins), who was already asked and has not reviewed since (alreadyAsked, with when), and who was refused: GitHub does not notify an already-asked reviewer again, so nothing new started for them. again asks them anew. Refused for another task's pull request.

```json
{
  "type": "object",
  "properties": {
    "pr": {
      "type": "string",
      "description": "the pull request: its number, repo#number, owner/repo#number or URL, one of your task's"
    },
    "logins": {
      "type": [
        "null",
        "array"
      ],
      "items": {
        "type": "string"
      },
      "description": "GitHub logins to ask for a review, collaborators on the repository only; a team of the repository's owner as org/slug"
    },
    "again": {
      "type": "boolean",
      "description": "ask reviewers who were already asked again: dude takes their pending request back and makes it anew, which GitHub does notify them of. Only when the reviewer shows no sign of working on it: taking a request back can interrupt a review under way, and an automated reviewer may stop and start over. Leave it out otherwise"
    }
  },
  "required": [
    "pr",
    "logins"
  ],
  "additionalProperties": false
}
```
