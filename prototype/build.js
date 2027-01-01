const fs=require('fs'),d=__dirname;fs.writeFileSync(d+'/page.html',fs.readFileSync(d+'/page.template.html','utf8').replace('/*UI*/',()=>fs.readFileSync(d+'/ui.js','utf8')));
