package server

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
 "io"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

func appSnapshotRoot(id int64) string {
	return filepath.Join(snapshotRoot,"apps",strconv.FormatInt(id,10))
}

func createAppSnapshot(ctx context.Context,cfg Config,id int64)(snapshotIndex,error){
	idx:=snapshotIndex{Version:1,CreatedAt:time.Now().UTC(),AppID:id}
	idx.ID=idx.CreatedAt.Format(snapshotStamp)
	a,err:=cfg.Apps.Get(id)
	if err!=nil{return idx,err}
	idx.Owner=a.User;idx.Application=a.Name
	if !backupUsername.MatchString(a.User)||!snapshotSegment.MatchString(a.Name)||filepath.Clean(a.Root)!=filepath.Join("/home",a.User,"apps",a.Name){
		return idx,errors.New("unsupported application root")
	}
	root:=appSnapshotRoot(id)
	if err:=os.MkdirAll(root,0700);err!=nil{return idx,err}
	dir,err:=os.MkdirTemp(root,".snapshot-*")
	if err!=nil{return idx,err}
	defer os.RemoveAll(dir)
    var names []string
    err=collectAppSnapshot(ctx,cfg,id,&idx,func(name string,produce func(io.Writer)error)error{
        dst:=filepath.Join(dir,filepath.FromSlash(name))
        if err:=os.MkdirAll(filepath.Dir(dst),0700);err!=nil{return err}
        f,err:=os.OpenFile(dst,os.O_CREATE|os.O_EXCL|os.O_WRONLY,0600)
        if err!=nil{return err}
        runErr:=produce(f)
        closeErr:=f.Close()
        if err:=errors.Join(runErr,closeErr);err!=nil{return err}
        names=append(names,name)
        return nil
    },func(owner,root,name string)error{
        if err:=os.MkdirAll(filepath.Join(dir,"files"),0700);err!=nil{return err}
        if err:=archiveSnapshotFiles(ctx,owner,root,filepath.Join(dir,name));err!=nil{return err}
        names=append(names,name)
        return nil
    })
    if err!=nil{return idx,err}
    return publishSnapshot(ctx,idx,dir,root,names)
}

func collectAppSnapshot(ctx context.Context,cfg Config,id int64,idx *snapshotIndex,write func(string,func(io.Writer)error)error,archive func(string,string,string)error)error{
    a,err:=cfg.Apps.Get(id);if err!=nil{return err}
    if idx.AppID!=id||idx.Owner!=a.User||idx.Application!=a.Name||filepath.Clean(a.Root)!=filepath.Join("/home",a.User,"apps",a.Name){return errors.New("application snapshot mismatch")}
	deploy,err:=cfg.Apps.DeployConfig(id);if err!=nil{return err}
	cron,err:=cfg.Apps.CronJobs(ctx,id);if err!=nil{return err}
	config:=map[string]any{"app":a,"deploy":deploy,"cron":cron}
	if cfg.Caddy!=nil{
		sites,err:=cfg.Caddy.Sites();if err!=nil{return err}
		for _,site:=range sites{if site.AppID==id{config["caddy"]=site;break}}
	}
	if cfg.Databases!=nil{
		bindings,err:=cfg.Databases.AttachmentsForApp(id);if err!=nil{return err}
		config["database_bindings"]=bindings
		seen:=map[int64]bool{}
		var dbs []any
		for _,binding:=range bindings{
			if seen[binding.DatabaseID]{continue};seen[binding.DatabaseID]=true
			db,err:=cfg.Databases.Get(binding.DatabaseID);if err!=nil{return err}
			dbs=append(dbs,db)
			name:="databases/"+db.Engine+"/"+db.Name+".sql.gz"
			if !validSnapshotPath(name){return errors.New("invalid database path")}
			if err:=write(name,func(dst io.Writer)error{return cfg.Databases.BackupStream(ctx,db.ID,dst)});err!=nil{return err}
		}
		config["databases"]=dbs
	}
	data,err:=json.Marshal(config);if err!=nil{return err}
	if err:=write("config.tar.gz",func(dst io.Writer)error{return writeAppSnapshotConfigTo(dst,data)});err!=nil{return err}
	name:="files/"+a.User+".tar.gz"
	if err:=archive(a.User,a.Root,name);err!=nil{return fmt.Errorf("archive application %s: %w",a.Name,err)}
	return nil
}

func writeAppSnapshotConfig(path string,data []byte)(err error){
	f,err:=os.OpenFile(path,os.O_CREATE|os.O_EXCL|os.O_WRONLY,0600)
	if err!=nil{return err}
	defer func(){if e:=f.Close();err==nil{err=e}}()
	return writeAppSnapshotConfigTo(f,data)
}

func writeAppSnapshotConfigTo(dst io.Writer,data []byte)(err error){
	gz:=gzip.NewWriter(dst)
	defer func(){if e:=gz.Close();err==nil{err=e}}()
	tw:=tar.NewWriter(gz)
	defer func(){if e:=tw.Close();err==nil{err=e}}()
	return writeTarBytes(tw,"app.json",data)
}

func (m *snapshotManager) appPolicyKey(id int64)string{
	return "app."+strconv.FormatInt(id,10)+"."
}

func (m *snapshotManager) appLocal(ctx context.Context,id int64,scheduled bool)error{
	if _,err:=createAppSnapshot(ctx,m.cfg,id);err!=nil{return err}
	key:=m.appPolicyKey(id)
	if err:=pruneLocalSnapshots(appSnapshotRoot(id),m.policyFor(key).LocalKeep,m.setting(key+"cloud_pending"));err!=nil{return err}
	if scheduled{return m.cfg.State.SetSetting("snapshot."+key+"local_last",time.Now().UTC().Format("2006-01-02"))}
	return nil
}

func (m *snapshotManager) appCloud(ctx context.Context,id int64,scheduled bool)error{
    key:=m.appPolicyKey(id)
    if m.cfg.Databases==nil{return errors.New("database manager unavailable")}
    client,remote,err:=m.cfg.Databases.YandexStorage();if err!=nil{return err}
    a,err:=m.cfg.Apps.Get(id);if err!=nil{return err}
    if !backupUsername.MatchString(a.User)||!snapshotSegment.MatchString(a.Name){return errors.New("invalid application path")}
    remote+="/projects/"+a.User+"/"+a.Name
    root:=appSnapshotRoot(id)
    pending:=m.setting(key+"cloud_pending")
    if validSnapshotID(pending){
        idx,err:=readSnapshotIndex(filepath.Join(root,pending),pending)
        if err==nil{
            if idx.AppID!=id||idx.Owner!=a.User||idx.Application!=a.Name{return errors.New("pending application snapshot no longer matches")}
            if err:=m.uploadAt(ctx,idx,root,remote);err!=nil{return err}
            if err:=m.finishPending(root,key,idx.ID);err!=nil{return err}
        }else if !errors.Is(err,os.ErrNotExist){return err}else{
            if err:=m.cfg.State.SetSetting("snapshot."+key+"cloud_pending","");err!=nil{return err}
            if err:=m.streamAppSnapshot(ctx,client,remote,id);err!=nil{return err}
        }
    }else if err:=m.streamAppSnapshot(ctx,client,remote,id);err!=nil{return err}
    if err:=m.pruneCloud(ctx,remote,m.policyFor(key).CloudKeep);err!=nil{return err}
    if scheduled{return m.cfg.State.SetSetting("snapshot."+key+"cloud_last",time.Now().UTC().Format("2006-01-02"))}
    return nil
}
