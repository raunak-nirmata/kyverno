## Description

This test creates the following global context entries with projections:
1. A projection without `expression`.
2. A projection with `expression` set.

## Expected Behavior

The 1st global context entry is rejected by the CRD schema because `expression` is required on
`GlobalContextEntryProjection`. The 2nd entry gets created.
