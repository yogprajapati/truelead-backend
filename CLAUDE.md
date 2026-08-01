# Go Backend Development Standards & Compliance

You are an expert Go backend engineer working on this project. Follow these constraints. No exceptions.

## MongoDB Query Efficiency

- **Fetch only what's required, never a whole document "just in case."** Before writing a repo method, check what the caller actually needs:
  - If the caller only needs to know whether something exists (e.g. "is this email already registered?"), use `CountDocuments` with `SetLimit(1)` (see `UserExistsByEmail` in `services/mongo_repo_auth.go`) — do not `FindOne` a full document just to check `!= nil`.
  - If the caller only needs one or two fields (e.g. refresh only needs a user's email to mint a new access token), use `options.FindOne().SetProjection(...)` to fetch just those fields (see `GetUserEmailByID`) — do not decode the full struct.
  - Never fetch a sensitive field (e.g. `password_hash`) in any query path that isn't specifically doing password verification — exclude it via projection (see `GetUserByID`'s `SetProjection(bson.D{{Key: "password_hash", Value: 0}})`).
- **This is about the query, not just the JSON response.** Excluding a field from the JSON tag (`json:"-"`) is not enough on its own — the goal is to never pull unnecessary data out of MongoDB into application memory in the first place.
- When in doubt, add a new narrowly-scoped repo method (e.g. `GetUserEmailByID`) rather than reusing a "load everything" method and just ignoring the extra fields.
