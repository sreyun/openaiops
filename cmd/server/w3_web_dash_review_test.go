package main

import "testing"

// W3 r1-8: a stored data-source password is reused only for the endpoint it
// was saved for.
func TestDataSourceSecretNotReusedForOtherEndpoint(t *testing.T) {
	cs := newTestConfigStore(t)
	ds, err := cs.AddDataSource(DataSource{Name: "pg", Type: "postgres", URL: "db.internal", Port: 5432, Database: "app", AuthUser: "ro", AuthPass: "s3cret", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	moved := ds
	moved.URL, moved.AuthPass = "attacker.example.com", "****"
	if err := cs.UpdateDataSource(ds.ID, moved); err == nil {
		t.Fatal("stored password reused for a different host")
	}
	same := ds
	same.Name, same.AuthPass = "pg-renamed", "****"
	if err := cs.UpdateDataSource(ds.ID, same); err != nil {
		t.Fatalf("rename with masked password refused: %v", err)
	}
	if got, _ := cs.GetDataSource(ds.ID); got.AuthPass != "s3cret" || got.Name != "pg-renamed" {
		t.Fatalf("after rename: %+v", got)
	}
}
