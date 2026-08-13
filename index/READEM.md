# Session Index Component

This component is implemented by referencing GitLab's session management functionality. It reuses the existing session storage interface to store the index relationship between index values (e.g., uid) and session ID lists, facilitating the implementation of per-user session management at the upper layer.

## Underlying Storage Adaptation

`ProviderSupportIndex` extends the `Provider` interface to support concurrent writes to session indices.
The specific read-write workflows are as follows:

Read-only workflow:

1. ProviderSupportIndex.PeekIndex() -> snapshot(SessionIndexReadOnly) - Get a read-only copy
2. snapshot.Get() -> sid_list([]string) - Read the session ID list

Read-modify-write workflow:
1. ProviderSupportIndex.ReadIndex() -> indexStore(SessionIndex) - Get a modifiable copy, enter critical section
2. indexStore.Get() -> sid_list([]string) - Read the session ID list
3. indexStore.Set(sid_list) - Modify the session ID list
4. indexStore.Release() -> error - Execute write to storage, retry if write conflict returns ErrLockConflict

## Application Layer Usage

1. Enable the component through configuration parameters during initialization

```GO
    var options Options{}
    // ....
    options.IndexerOptions.EnableIndex = true
    options.IndexerOptions.Indexer = "uid"

    sessioner, err := Sessioner(opt)
```

2. Set index and release

```GO
   // .... 
   sessioner.Set("uid", 5)
   sessioner.Release()
   // ...
```

3. Query and delete from any handler

```GO
func Handler(resp http.ResponseWriter, req *http.Request) {
	sess := GetSession(req)

    // list
	sessionList, err := sess.ListStoreByIndexer(5)

    // delete
	sess.DestroySessionByID(sessionList[0].ID(), 5)
}

```
