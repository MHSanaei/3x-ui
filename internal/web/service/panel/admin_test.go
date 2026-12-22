package panel

import (
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/permission"
)

func freshAdminDB(t *testing.T) {
	t.Helper()
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	if err := database.GetDB().Where("1 = 1").Delete(&model.User{}).Error; err != nil {
		t.Fatalf("clear users: %v", err)
	}
}

func TestAdminServiceLifecycle(t *testing.T) {
	freshAdminDB(t)
	svc := &AdminService{}
	owner, err := svc.Create("owner", "s3cret-Pass", permission.RoleAdmin, nil)
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	if owner.Role != permission.RoleAdmin {
		t.Fatalf("owner role = %q, want admin", owner.Role)
	}
	if _, err := svc.Create("owner", "other-Pass", permission.RoleOperator, nil); err == nil {
		t.Fatal("duplicate username accepted")
	}
	op, err := svc.Create("reseller", "s3cret-Pass", permission.RoleOperator, []string{"dashboard.view", "inbounds.view"})
	if err != nil {
		t.Fatalf("create operator: %v", err)
	}
	if len(op.Permissions) != 2 {
		t.Fatalf("operator permissions = %v, want 2 keys", op.Permissions)
	}
	if err := svc.Update(op.Id, "reseller2", "", permission.RoleOperator, []string{"clients.view"}, owner.Id); err != nil {
		t.Fatalf("update operator: %v", err)
	}
	got, err := svc.GetView(op.Id)
	if err != nil || got.Username != "reseller2" || len(got.Permissions) != 1 || got.Permissions[0] != "clients.view" {
		t.Fatalf("updated view = %+v, %v", got, err)
	}
	if err := svc.Delete(op.Id, owner.Id); err != nil {
		t.Fatalf("delete operator: %v", err)
	}
	if err := svc.Delete(owner.Id, owner.Id); err == nil {
		t.Fatal("caller deleted its own account")
	}
	if err := svc.Delete(owner.Id, op.Id); err == nil {
		t.Fatal("deleted the last admin")
	}
}

func TestAdminServiceRefusesDeleteWithOwnedInbounds(t *testing.T) {
	freshAdminDB(t)
	svc := &AdminService{}
	owner, err := svc.Create("owner", "s3cret-Pass", permission.RoleAdmin, nil)
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	second, err := svc.Create("second", "s3cret-Pass", permission.RoleAdmin, nil)
	if err != nil {
		t.Fatalf("create second: %v", err)
	}
	inbound := &model.Inbound{UserId: owner.Id, Remark: "owned", Tag: "owned-tag"}
	if err := database.GetDB().Create(inbound).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}
	if err := svc.Delete(owner.Id, second.Id); err == nil {
		t.Fatal("deleted an admin that still owns an inbound")
	}
	if err := database.GetDB().Delete(&model.Inbound{}, inbound.Id).Error; err != nil {
		t.Fatalf("delete inbound: %v", err)
	}
	if err := svc.Delete(owner.Id, second.Id); err != nil {
		t.Fatalf("delete after moving inbounds: %v", err)
	}
}

func TestAdminServiceRefusesSelfUpdate(t *testing.T) {
	freshAdminDB(t)
	svc := &AdminService{}
	owner, err := svc.Create("owner", "s3cret-Pass", permission.RoleAdmin, nil)
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	second, err := svc.Create("second", "s3cret-Pass", permission.RoleStandard, []string{"clients.view"})
	if err != nil {
		t.Fatalf("create second: %v", err)
	}
	if err := svc.Update(owner.Id, owner.Username, "", permission.RoleFullAccess, []string{"admins.edit"}, owner.Id); err == nil {
		t.Fatal("an admin changed its own permissions")
	}
	if err := svc.Update(second.Id, "second", "", permission.RoleStandard, []string{"clients.view"}, owner.Id); err != nil {
		t.Fatalf("owner could not edit another admin: %v", err)
	}
}

func TestAdminServiceKeepsLastAdminOnDemotion(t *testing.T) {
	freshAdminDB(t)
	svc := &AdminService{}
	owner, err := svc.Create("owner", "s3cret-Pass", permission.RoleAdmin, nil)
	if err != nil {
		t.Fatalf("create owner: %v", err)
	}
	operator, err := svc.Create("operator", "s3cret-Pass", permission.RoleStandard, []string{"admins.edit"})
	if err != nil {
		t.Fatalf("create operator: %v", err)
	}
	if err := svc.Update(owner.Id, "owner", "", permission.RoleOperator, nil, operator.Id); err == nil {
		t.Fatal("demoted the last admin")
	}
	if _, err := svc.Create("second", "s3cret-Pass", permission.RoleAdmin, nil); err != nil {
		t.Fatalf("create second admin: %v", err)
	}
	if err := svc.Update(owner.Id, "owner", "", permission.RoleOperator, nil, operator.Id); err != nil {
		t.Fatalf("demote with another admin present: %v", err)
	}
}
