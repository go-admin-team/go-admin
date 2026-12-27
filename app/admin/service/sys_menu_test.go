package service_test

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/go-admin-team/go-admin-core/v2/logger"
	coreService "github.com/go-admin-team/go-admin-core/v2/sdk/service"
	"gorm.io/gorm"

	"go-admin/app/admin/models"
	adminService "go-admin/app/admin/service"
	"go-admin/app/admin/service/dto"
)

// newMenuTestDB creates an in-memory database for menu service tests.
func newMenuTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get sqlite connection pool: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() {
		if err := sqlDB.Close(); err != nil {
			t.Errorf("close sqlite: %v", err)
		}
	})
	if err := db.AutoMigrate(&models.SysMenu{}, &models.SysApi{}, &models.SysRole{}); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	return db
}

// newMenuService creates a menu service backed by the test database.
func newMenuService(db *gorm.DB) *adminService.SysMenu {
	return &adminService.SysMenu{Service: coreService.Service{
		Orm: db,
		Log: logger.NewHelper(logger.DefaultLogger),
	}}
}

// insertMenu inserts a menu through the service and returns the stored row.
func insertMenu(t *testing.T, db *gorm.DB, req dto.SysMenuInsertReq) models.SysMenu {
	t.Helper()
	svc := newMenuService(db)
	svc.Insert(&req)
	if svc.Error != nil {
		t.Fatalf("insert menu %q: %v", req.MenuName, svc.Error)
	}
	var menu models.SysMenu
	if err := db.First(&menu, req.MenuId).Error; err != nil {
		t.Fatalf("read menu %q: %v", req.MenuName, err)
	}
	return menu
}

// menuInsert builds a basic menu insert request.
func menuInsert(name string, parentID int) dto.SysMenuInsertReq {
	return dto.SysMenuInsertReq{
		MenuName: name,
		Title:    name,
		MenuType: "M",
		ParentId: parentID,
		Visible:  "1",
	}
}

// menuUpdate builds a basic menu update request.
func menuUpdate(menu models.SysMenu, parentID int) dto.SysMenuUpdateReq {
	return dto.SysMenuUpdateReq{
		MenuId:   menu.MenuId,
		MenuName: menu.MenuName,
		Title:    menu.Title,
		MenuType: menu.MenuType,
		ParentId: parentID,
		Visible:  menu.Visible,
		Sort:     menu.Sort,
	}
}

// grantRoleMenus creates a role and grants it the supplied menus.
func grantRoleMenus(t *testing.T, db *gorm.DB, menus ...models.SysMenu) string {
	t.Helper()
	role := models.SysRole{RoleName: "operator", RoleKey: "operator", SysMenu: &menus}
	if err := db.Create(&role).Error; err != nil {
		t.Fatalf("create role with menu grants: %v", err)
	}
	return role.RoleKey
}

// TestSysMenuInsertBuildsNormalParentPaths verifies that a normal parent-child
// menu insert persists the parent ID and materialized paths for both menus.
func TestSysMenuInsertBuildsNormalParentPaths(t *testing.T) {
	db := newMenuTestDB(t)
	root := insertMenu(t, db, menuInsert("root", 0))
	child := insertMenu(t, db, menuInsert("child", root.MenuId))

	if root.Paths != "/0/"+strconv.Itoa(root.MenuId) {
		t.Fatalf("root paths = %q, want /0/%d", root.Paths, root.MenuId)
	}
	if child.ParentId != root.MenuId || child.Paths != root.Paths+"/"+strconv.Itoa(child.MenuId) {
		t.Fatalf("child = parent %d, paths %q, want parent %d and %q", child.ParentId, child.Paths, root.MenuId, root.Paths+"/"+strconv.Itoa(child.MenuId))
	}
}

// TestSysMenuRoleIncludesSharedParentOnce verifies that two granted menus with
// one shared parent produce one parent node and retain both child nodes.
func TestSysMenuRoleIncludesSharedParentOnce(t *testing.T) {
	db := newMenuTestDB(t)
	root := insertMenu(t, db, menuInsert("shared", 0))
	left := insertMenu(t, db, menuInsert("left", root.MenuId))
	right := insertMenu(t, db, menuInsert("right", root.MenuId))
	roleKey := grantRoleMenus(t, db, left, right)

	menus, err := newMenuService(db).SetMenuRole(roleKey)
	if err != nil {
		t.Fatalf("set menu role: %v", err)
	}
	if len(menus) != 1 || menus[0].MenuId != root.MenuId {
		t.Fatalf("top-level menus = %+v, want shared parent %d once", menus, root.MenuId)
	}
	var childIDs []int
	for _, child := range menus[0].Children {
		childIDs = append(childIDs, child.MenuId)
	}
	slices.Sort(childIDs)
	if want := []int{left.MenuId, right.MenuId}; !slices.Equal(childIDs, want) {
		t.Fatalf("shared parent's children = %v, want %v", childIDs, want)
	}
}

// TestSysMenuRoleRejectsExistingParentCycle verifies that loading a role whose
// menu graph already contains a parent cycle returns an error instead of
// recursing forever.
func TestSysMenuRoleRejectsExistingParentCycle(t *testing.T) {
	db := newMenuTestDB(t)
	root := insertMenu(t, db, menuInsert("root", 0))
	child := insertMenu(t, db, menuInsert("child", root.MenuId))

	roleKey := grantRoleMenus(t, db, child)
	// Simulate a cycle stored before parent validation was added.
	if err := db.Model(&root).Update("parent_id", child.MenuId).Error; err != nil {
		t.Fatalf("create existing parent cycle: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	menus, err := newMenuService(db.WithContext(ctx)).SetMenuRole(roleKey)
	if err == nil || !strings.Contains(err.Error(), "menu parent cycle detected") {
		t.Fatalf("load role menus error = %v, want cycle error", err)
	}
	if len(menus) != 0 {
		t.Fatalf("got %d menus for a cyclic role, want none", len(menus))
	}
}

// TestSysMenuUpdateMovesSubtreePaths verifies that a valid menu move updates
// the moved menu and every descendant to the new materialized path.
func TestSysMenuUpdateMovesSubtreePaths(t *testing.T) {
	db := newMenuTestDB(t)
	oldRoot := insertMenu(t, db, menuInsert("old-root", 0))
	newRoot := insertMenu(t, db, menuInsert("new-root", 0))
	child := insertMenu(t, db, menuInsert("child", oldRoot.MenuId))
	grandchild := insertMenu(t, db, menuInsert("grandchild", child.MenuId))

	svc := newMenuService(db)
	req := menuUpdate(child, newRoot.MenuId)
	req.Paths = newRoot.Paths + "/" + strconv.Itoa(child.MenuId)
	svc.Update(&req)
	if svc.Error != nil {
		t.Fatalf("move menu: %v", svc.Error)
	}
	var moved, movedGrandchild models.SysMenu
	if err := db.First(&moved, child.MenuId).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.First(&movedGrandchild, grandchild.MenuId).Error; err != nil {
		t.Fatal(err)
	}
	if moved.ParentId != newRoot.MenuId || movedGrandchild.ParentId != child.MenuId {
		t.Errorf("parent IDs after move = [%d, %d], want [%d, %d]",
			moved.ParentId, movedGrandchild.ParentId, newRoot.MenuId, child.MenuId)
	}
	if moved.Paths != newRoot.Paths+"/"+strconv.Itoa(child.MenuId) {
		t.Errorf("moved child paths = %q, want %q", moved.Paths, newRoot.Paths+"/"+strconv.Itoa(child.MenuId))
	}
	if movedGrandchild.Paths != moved.Paths+"/"+strconv.Itoa(grandchild.MenuId) {
		t.Errorf("moved grandchild paths = %q, want %q", movedGrandchild.Paths, moved.Paths+"/"+strconv.Itoa(grandchild.MenuId))
	}
}

// TestSysMenuInvalidUpdateRollsBackParentAndAPIChanges verifies that a cyclic
// update fails atomically and restores the menu row and its API association.
func TestSysMenuInvalidUpdateRollsBackParentAndAPIChanges(t *testing.T) {
	db := newMenuTestDB(t)
	api := models.SysApi{Handle: "list", Title: "list", Path: "/list", Action: "GET", Type: "BUS"}
	if err := db.Create(&api).Error; err != nil {
		t.Fatal(err)
	}
	rootReq := menuInsert("root", 0)
	rootReq.Apis = []int{api.Id}
	root := insertMenu(t, db, rootReq)
	child := insertMenu(t, db, menuInsert("child", root.MenuId))

	svc := newMenuService(db)
	req := menuUpdate(root, child.MenuId)
	req.Paths = child.Paths + "/" + strconv.Itoa(root.MenuId)
	// Update deletes associations before validating the parent. The transaction
	// must restore this API binding when cycle validation fails.
	svc.Update(&req)
	if svc.Error == nil || !strings.Contains(svc.Error.Error(), "menu parent cycle detected") {
		t.Fatalf("cycle update error = %v, want cycle error", svc.Error)
	}
	var after models.SysMenu
	if err := db.First(&after, root.MenuId).Error; err != nil {
		t.Fatal(err)
	}
	if after.ParentId != 0 || after.Paths != root.Paths {
		t.Fatalf("root after rollback = parent %d, paths %q, want parent 0 and %q", after.ParentId, after.Paths, root.Paths)
	}
	var bindingCount int64
	if err := db.Table("sys_menu_api_rule").Where("sys_menu_menu_id = ? AND sys_api_id = ?", root.MenuId, api.Id).Count(&bindingCount).Error; err != nil {
		t.Fatal(err)
	}
	if bindingCount != 1 {
		t.Fatalf("API bindings after rollback = %d, want 1", bindingCount)
	}
}
